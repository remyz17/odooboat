package app

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// ErrDatabase: a database could not be selected, found, or changed.
var ErrDatabase = errors.New("database operation failed")

// maintenanceDatabase is PostgreSQL's default database. It is never an Odoo
// database, and psql falls back to it when there is none (ADR 0010 §4).
const maintenanceDatabase = "postgres"

// postgresSystemUser runs psql in the server container, over its local
// socket (ADR 0010 §2).
const postgresSystemUser = "postgres"

type ShellRequest struct {
	Selector Selector
	Database string
	Args     []string
	Session  Session
}

type PsqlRequest struct {
	Selector Selector
	Database string
	Args     []string
	Session  Session
}

// shellCommand never serves HTTP: with workers above 0, Odoo's shell would
// otherwise start a prefork server on the port the running Odoo uses.
func shellCommand(db string, args []string) []string {
	return append([]string{"odoo", "shell", "--config", path.Join(envspec.RunDir, envspec.ConfFile), "--no-http", "-d", db}, args...)
}

// psqlCommand stops a script at its first error, so a failing script exits
// non-zero; later arguments can override it.
func psqlCommand(db string, args []string) []string {
	return append([]string{"psql", "-U", envspec.PostgresUser, "-v", "ON_ERROR_STOP=1", "-d", connectTo(db)}, args...)
}

// Shell opens Odoo's shell on a database, in the running Odoo container.
func (s WorkspaceService) Shell(ctx context.Context, req ShellRequest) (SessionResult, error) {
	b, release, err := s.connectBound(ctx, req.Selector)
	if err != nil {
		return SessionResult{}, err
	}
	defer release()
	db, err := b.database(ctx, req.Database, false, req.Session)
	if err != nil {
		return SessionResult{}, err
	}
	if err := b.checkSeries(ctx, db); err != nil {
		return SessionResult{}, err
	}
	return b.exec(ctx, runtime.RoleOdoo, runtime.ExecRequest{Cmd: shellCommand(db, req.Args)}, req.Session)
}

// Psql opens psql on a database, in the running PostgreSQL container.
func (s WorkspaceService) Psql(ctx context.Context, req PsqlRequest) (SessionResult, error) {
	b, release, err := s.connectBound(ctx, req.Selector)
	if err != nil {
		return SessionResult{}, err
	}
	defer release()
	db, err := b.database(ctx, req.Database, true, req.Session)
	if err != nil {
		return SessionResult{}, err
	}
	return b.exec(ctx, runtime.RolePostgres, runtime.ExecRequest{Cmd: psqlCommand(db, req.Args), User: postgresSystemUser}, req.Session)
}

// database applies the selection of ADR 0012 §2: the requested database,
// else the configured default, else the only candidate, else psql's
// maintenance database.
func (b boundEnvironment) database(ctx context.Context, requested string, maintenanceOK bool, s Session) (string, error) {
	if requested != "" {
		return requested, nil
	}
	pg, err := b.running(ctx, runtime.RolePostgres)
	if err != nil {
		return "", err
	}
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return "", err
	}
	configured := b.cfg.Database.Name
	name, names := defaultDatabase(configured, dbs)
	switch {
	case name != "":
		if s.Reporter != nil {
			s.Reporter.Report(DatabaseSelected{Name: name})
		}
		return name, nil
	case configured != "":
		return "", WithHint(fmt.Errorf("%w: configured database %q does not exist in environment %q",
			ErrDatabase, configured, b.cfg.EnvironmentName), "odooboat db list")
	case len(names) > 1:
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = fmt.Sprintf("%q", n)
		}
		return "", WithHint(fmt.Errorf("%w: environment %q has several databases (%s)",
			ErrDatabase, b.cfg.EnvironmentName, strings.Join(quoted, ", ")), "choose one with -d, or set database.name")
	case maintenanceOK:
		return maintenanceDatabase, nil
	}
	where := "the database manager at /web/database/manager"
	if odoo, err := b.running(ctx, runtime.RoleOdoo); err == nil && odooURL(odoo) != "" {
		where = "the database manager at " + odooURL(odoo) + "/web/database/manager"
	}
	return "", WithHint(fmt.Errorf("%w: environment %q has no database yet", ErrDatabase, b.cfg.EnvironmentName),
		"create one with "+where)
}
