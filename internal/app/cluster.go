package app

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// clusterStateScript reads, before any change, whether Odoo's role is a
// superuser, as in a cluster of an earlier build, and the state of the
// template: ready, interrupted, foreign or missing.
const clusterStateScript = `SELECT coalesce((SELECT rolsuper FROM pg_roles WHERE rolname = :'odoo'), false),
  coalesce((SELECT CASE WHEN pg_get_userbyid(datdba) <> :'super' THEN 'foreign'
                        WHEN datistemplate THEN 'ready' ELSE 'interrupted' END
            FROM pg_database WHERE datname = :'template'), 'missing');
`

// rolesScript brings the roles to ADR 0015 §2. It sets Odoo's password and
// resets its settings every time, because code in a dataset can change them.
const rolesScript = `ALTER ROLE :"super" PASSWORD NULL;
SELECT NOT EXISTS (SELECT FROM pg_roles WHERE rolname = :'odoo') AS no_odoo,
       NOT EXISTS (SELECT FROM pg_roles WHERE rolname = :'staging') AS no_staging \gset
\if :no_odoo
CREATE ROLE :"odoo";
\endif
\if :no_staging
CREATE ROLE :"staging" NOLOGIN;
\endif
ALTER ROLE :"odoo" RESET ALL;
ALTER ROLE :"odoo" LOGIN CREATEDB PASSWORD :'password';
GRANT :"staging" TO :"odoo";
`

// emptyDatabaseScript creates a database as Odoo does, from template0.
const emptyDatabaseScript = `CREATE DATABASE :"name" OWNER :"role" ENCODING 'unicode' LC_COLLATE 'C' TEMPLATE template0;
`

// sealTemplateScript is the last change of a template: one that is not
// marked was interrupted.
const sealTemplateScript = `ALTER DATABASE :"name" WITH ALLOW_CONNECTIONS false IS_TEMPLATE true;
`

// prepareCluster gives the cluster its roles and the template that odoo.conf
// names (ADR 0015 §2, §4). It runs at every up, once PostgreSQL is ready and
// before anything else uses it.
func (b boundEnvironment) prepareCluster(ctx context.Context, pg runtime.ContainerInfo) error {
	template := envspec.TemplateFor(b.cfg)
	out, err := b.runSQL(ctx, pg, maintenanceDatabase, clusterStateScript,
		map[string]string{"odoo": envspec.PostgresUser, "super": envspec.SuperUser, "template": template})
	if err != nil {
		return err
	}
	odooSuperuser, state, ok := strings.Cut(strings.TrimSpace(out), "|")
	if !ok {
		return fmt.Errorf("%w: reading the state of the cluster: %q", ErrDatabase, out)
	}
	if odooSuperuser == "t" {
		return b.unconverted()
	}
	if state == "foreign" {
		return WithHint(fmt.Errorf("%w: database %q is not odooboat's template", ErrConflict, template), "rename it, then run odooboat up")
	}
	if _, err := b.runSQL(ctx, pg, maintenanceDatabase, rolesScript, map[string]string{"super": envspec.SuperUser,
		"odoo": envspec.PostgresUser, "password": envspec.PostgresPassword, "staging": envspec.StagingRole}); err != nil {
		return err
	}
	if state == "ready" {
		return nil
	}
	return b.createTemplate(ctx, pg, template, state == "interrupted")
}

func (b boundEnvironment) createTemplate(ctx context.Context, pg runtime.ContainerInfo, name string, interrupted bool) error {
	if interrupted {
		if _, err := b.runSQL(ctx, pg, maintenanceDatabase, dropScript, map[string]string{"name": name}); err != nil {
			return err
		}
	}
	if _, err := b.runSQL(ctx, pg, maintenanceDatabase, emptyDatabaseScript,
		map[string]string{"name": name, "role": envspec.SuperUser}); err != nil {
		return err
	}
	if err := b.prepareDatabase(ctx, pg, name, envspec.PostgresUser, envspec.TemplateExtensions(b.cfg)); err != nil {
		return err
	}
	_, err := b.runSQL(ctx, pg, maintenanceDatabase, sealTemplateScript, map[string]string{"name": name})
	return err
}

// prepareDatabase creates extensions in the empty database db, usable by
// role. It is the superuser's only work outside the maintenance database.
func (b boundEnvironment) prepareDatabase(ctx context.Context, pg runtime.ContainerInfo, db, role string, extensions []string) error {
	_, err := b.runSQLAs(ctx, pg, envspec.SuperUser, db, prepareScript(b.cfg.Postgres, extensions), map[string]string{"db": db, "role": role})
	return err
}

// prepareScript creates extensions, which hold no quote (archive's accepted
// list), as role when PostgreSQL has trusted extensions, so that role owns
// them; PostgreSQL 12 has none. Odoo's indexes call unaccent(text), which
// must be immutable, and Odoo 18.0 alters it again at every creation, which
// only its owner may do.
//
// vector comes first and stays the superuser's: only a superuser may create it,
// and the owner of its C functions could crash the server by altering them. At
// that moment public is still the superuser's too, so no other role can put
// there an object that the extension's script would pick up (ADR 0016 §3).
func prepareScript(major int, extensions []string) string {
	var s strings.Builder
	if slices.Contains(extensions, config.ExtensionVector) {
		s.WriteString("CREATE EXTENSION \"vector\" WITH SCHEMA public;\n")
	}
	s.WriteString("GRANT CREATE ON DATABASE :\"db\" TO :\"role\";\nALTER SCHEMA public OWNER TO :\"role\";\n")
	if major >= 13 {
		s.WriteString("SET ROLE :\"role\";\n")
	}
	unaccent := false
	for _, name := range extensions {
		if name == config.ExtensionVector {
			continue
		}
		s.WriteString("CREATE EXTENSION " + strconv.Quote(name) + " WITH SCHEMA public;\n")
		unaccent = unaccent || name == "unaccent"
	}
	if major >= 13 {
		s.WriteString("RESET ROLE;\n")
	}
	if unaccent {
		s.WriteString("ALTER FUNCTION public.unaccent(text) IMMUTABLE;\nALTER FUNCTION public.unaccent(text) OWNER TO :\"role\";\n")
	}
	return s.String()
}
