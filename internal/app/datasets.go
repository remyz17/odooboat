package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// databaseInfo is one database of an environment's cluster, as pg_database
// describes it.
type databaseInfo struct {
	Name             string `json:"name"`
	Owner            string `json:"owner"`
	AllowConnections bool   `json:"allowConnections"`
}

// DatasetState is what a database is to odooboat (ADR 0012 §1, §9, A1.1).
type DatasetState string

const (
	DatasetReady DatasetState = "ready"
	// DatasetThrowaway carries the ob-test- prefix of test runs.
	DatasetThrowaway DatasetState = "throwaway"
	// DatasetPreparing is a clone or restore not yet published to Odoo: the
	// ob-restore- prefix, or ownership by the preparation role.
	DatasetPreparing DatasetState = "preparing"
	// DatasetClosed refuses connections, for example after an interrupted
	// clone.
	DatasetClosed DatasetState = "closed"
)

func datasetState(d databaseInfo) DatasetState {
	switch {
	case !d.AllowConnections:
		return DatasetClosed
	case strings.HasPrefix(d.Name, "ob-restore-") || d.Owner == envspec.StagingRole:
		return DatasetPreparing
	case strings.HasPrefix(d.Name, "ob-test-"):
		return DatasetThrowaway
	}
	return DatasetReady
}

// candidate reports whether the selection rule may choose d by itself.
func candidate(d databaseInfo) bool { return datasetState(d) == DatasetReady }

// defaultDatabase is the database chosen without -d (ADR 0012 §2). A
// configured name wins and never falls through to the rule: it is returned
// when it exists, else name is empty. Without one, candidates lists the
// databases the rule may choose, and name is set when there is exactly one.
func defaultDatabase(configured string, dbs []databaseInfo) (name string, candidates []string) {
	if configured != "" {
		for _, d := range dbs {
			if d.Name == configured {
				return configured, nil
			}
		}
		return "", nil
	}
	for _, d := range dbs {
		if candidate(d) {
			candidates = append(candidates, d.Name)
		}
	}
	if len(candidates) == 1 {
		name = candidates[0]
	}
	return name, candidates
}

// seriesOf is the series of base's latest_version, its first two
// components: 18.0.1.3 is 18.0, saas~18.2.1.3 is saas~18.2.
func seriesOf(latestVersion string) string {
	parts := strings.SplitN(latestVersion, ".", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "." + parts[1]
}

// runSQL runs script with psql on database db of the PostgreSQL container.
// Names reach SQL only through vars, as psql variables: psql interpolates
// them in a script read from stdin, never in -c.
func (b boundEnvironment) runSQL(ctx context.Context, pg runtime.ContainerInfo, db, script string, vars map[string]string) (string, error) {
	cmd := []string{"psql", "-U", envspec.PostgresUser, "-d", db, "-AtXq", "-v", "ON_ERROR_STOP=1"}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cmd = append(cmd, "-v", k+"="+vars[k])
	}
	cmd = append(cmd, "-f", "-")
	var out, errOut bytes.Buffer
	result, err := b.containers.ExecContainer(ctx, pg.ID, runtime.ExecRequest{Cmd: cmd, User: postgresSystemUser,
		Stdin: strings.NewReader(script), Stdout: &out, Stderr: &errOut})
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 {
		return "", fmt.Errorf("%w: psql on %q exited %d: %s", ErrDatabase, db, result.ExitCode, strings.TrimSpace(errOut.String()))
	}
	return out.String(), nil
}

const listDatabasesScript = `SELECT coalesce(json_agg(json_build_object(
  'name', datname, 'owner', pg_get_userbyid(datdba), 'allowConnections', datallowconn) ORDER BY datname), '[]')
FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres';
`

// listDatabases reads the cluster's databases, except templates and the
// maintenance database. JSON keeps any name intact.
func (b boundEnvironment) listDatabases(ctx context.Context, pg runtime.ContainerInfo) ([]databaseInfo, error) {
	out, err := b.runSQL(ctx, pg, maintenanceDatabase, listDatabasesScript, nil)
	if err != nil {
		return nil, err
	}
	var dbs []databaseInfo
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &dbs); err != nil {
		return nil, fmt.Errorf("%w: listing databases: %v", ErrDatabase, err)
	}
	return dbs, nil
}

// seriesScript reads base's latest_version only when ir_module_module
// exists, so a database that is not Odoo's is told apart by its result,
// never by an error message.
const seriesScript = `SELECT to_regclass('ir_module_module') IS NOT NULL AS is_odoo \gset
\if :is_odoo
SELECT coalesce((SELECT latest_version FROM ir_module_module WHERE name = 'base'), '');
\endif
`

// databaseSeries is the series of database db, "" when it is not an Odoo
// database (ADR 0012 §4).
func (b boundEnvironment) databaseSeries(ctx context.Context, pg runtime.ContainerInfo, db string) (string, error) {
	out, err := b.runSQL(ctx, pg, db, seriesScript, nil)
	if err != nil {
		return "", err
	}
	return seriesOf(strings.TrimSpace(out)), nil
}

// checkSeries refuses a database that is not Odoo's or belongs to another
// series, before Odoo runs on it (ADR 0012 §4).
func (b boundEnvironment) checkSeries(ctx context.Context, db string) error {
	pg, err := b.running(ctx, runtime.RolePostgres)
	if err != nil {
		return err
	}
	series, err := b.databaseSeries(ctx, pg, db)
	if err != nil {
		return err
	}
	switch {
	case series == "":
		return fmt.Errorf("%w: database %q is not an Odoo database", ErrIncompatibleData, db)
	case series != b.cfg.OdooVersion:
		return WithHint(fmt.Errorf("%w: database %q is Odoo %s; environment %q runs %s",
			ErrIncompatibleData, db, series, b.cfg.EnvironmentName, b.cfg.OdooVersion),
			"choose another database with -d; odooboat does not migrate datasets between series")
	}
	return nil
}

type DatabaseListRequest struct{ Selector Selector }

// DatasetInfo is one database as db list reports it. Series is empty when
// the database is not Odoo's or refuses connections.
type DatasetInfo struct {
	Name    string       `yaml:"name" json:"name"`
	Series  string       `yaml:"series,omitempty" json:"series,omitempty"`
	State   DatasetState `yaml:"state" json:"state"`
	Default bool         `yaml:"default" json:"default"`
}

type DatabaseListResult struct {
	Environment string `yaml:"environment" json:"environment"`
	// URL is the environment's Odoo URL, where its database manager is.
	URL         string                     `yaml:"url,omitempty" json:"url,omitempty"`
	Databases   []DatasetInfo              `yaml:"databases" json:"databases"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

// ListDatabases reports every database of the running environment with
// its series, state, and whether selection would choose it without -d
// (ADR 0012 §13). It is read-only and takes no lock.
func (s WorkspaceService) ListDatabases(ctx context.Context, req DatabaseListRequest) (DatabaseListResult, error) {
	b, release, err := s.connectBound(ctx, req.Selector)
	if err != nil {
		return DatabaseListResult{}, err
	}
	defer release()
	result := DatabaseListResult{Environment: b.cfg.EnvironmentName, Databases: []DatasetInfo{}, Preferences: b.cfg.Preferences}
	pg, err := b.running(ctx, runtime.RolePostgres)
	if err != nil {
		return result, err
	}
	if odoo, err := b.container(ctx, runtime.RoleOdoo); err == nil && odoo.State == runtime.ContainerRunning {
		result.URL = odooURL(odoo)
	}
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return result, err
	}
	chosen, _ := defaultDatabase(b.cfg.Database.Name, dbs)
	for _, d := range dbs {
		info := DatasetInfo{Name: d.Name, State: datasetState(d), Default: d.Name == chosen}
		if d.AllowConnections {
			if info.Series, err = b.databaseSeries(ctx, pg, d.Name); err != nil {
				return result, err
			}
		}
		result.Databases = append(result.Databases, info)
	}
	return result, nil
}
