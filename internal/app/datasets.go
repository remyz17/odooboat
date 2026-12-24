package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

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
	// Before the owner: a test run's dataset stays hidden while it runs.
	case strings.HasPrefix(d.Name, throwawayPrefix):
		return DatasetThrowaway
	case strings.HasPrefix(d.Name, "ob-restore-") || d.Owner == envspec.StagingRole:
		return DatasetPreparing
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

// roleFor is the role of odooboat's sessions on database db. No superuser
// session opens in a database that holds a dataset's content, whose code
// would run with its rights (ADR 0015 §1).
func roleFor(db string) string {
	if db == maintenanceDatabase {
		return envspec.SuperUser
	}
	return envspec.PostgresUser
}

// connectTo is the -d value that opens database db. PostgreSQL's programs
// read a bare name that holds "=" as a connection string, whose user wins
// over -U, and code in a dataset can rename Odoo's other databases
// (ADR 0015 §1).
func connectTo(db string) string {
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(db) + "'"
}

// runSQL runs script on database db, as the role that may open it.
func (b boundEnvironment) runSQL(ctx context.Context, pg runtime.ContainerInfo, db, script string, vars map[string]string) (string, error) {
	return b.runSQLAs(ctx, pg, roleFor(db), db, script, vars)
}

// noSuperUser is what a cluster made by an earlier build answers.
var noSuperUser = fmt.Sprintf("role %q does not exist", envspec.SuperUser)

// unconverted is the error of a cluster made when Odoo was its superuser.
func (b boundEnvironment) unconverted() error {
	return WithHint(fmt.Errorf("%w: the PostgreSQL cluster of environment %q was made by an earlier odooboat, where Odoo is its superuser",
		ErrIncompatibleData, b.cfg.EnvironmentName), "use the odooboat build that made it, or convert the cluster (ADR 0015 §6)")
}

// runSQLAs runs script with psql on database db of the PostgreSQL container.
// Names reach SQL only through vars, as psql variables: psql interpolates
// them in a script read from stdin, never in -c.
func (b boundEnvironment) runSQLAs(ctx context.Context, pg runtime.ContainerInfo, role, db, script string, vars map[string]string) (string, error) {
	cmd := []string{"psql", "-U", role, "-d", connectTo(db), "-AtXq", "-v", "ON_ERROR_STOP=1"}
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
		if role == envspec.SuperUser && strings.Contains(errOut.String(), noSuperUser) {
			return "", b.unconverted()
		}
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

const neutralizedScript = `SELECT EXISTS (SELECT 1 FROM ir_config_parameter
WHERE key = 'database.is_neutralized' AND lower(value) = 'true');
`

// databaseNeutralized reads whether database db is neutralized, by whichever
// command or tool: Odoo marks it in the database.
func (b boundEnvironment) databaseNeutralized(ctx context.Context, pg runtime.ContainerInfo, db string) (bool, error) {
	out, err := b.runSQL(ctx, pg, db, neutralizedScript, nil)
	return strings.TrimSpace(out) == "t", err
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
	// Origin is nil when the provenance is unknown: no record, or one
	// odooboat cannot read (ADR 0012 §3).
	Origin *DatasetOrigin `yaml:"origin,omitempty" json:"origin,omitempty"`
}

// DatasetOrigin is how a dataset was made, from its record.
type DatasetOrigin struct {
	Kind string    `yaml:"kind" json:"kind"`
	Time time.Time `yaml:"time" json:"time"`
}

type DatabaseListResult struct {
	Environment string `yaml:"environment" json:"environment"`
	// URL is the environment's Odoo URL, where its database manager is.
	URL         string                     `yaml:"url,omitempty" json:"url,omitempty"`
	Databases   []DatasetInfo              `yaml:"databases" json:"databases"`
	Warnings    []string                   `yaml:"warnings,omitempty" json:"warnings,omitempty"`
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
	var records map[string]datasetRecord
	odoo, err := b.container(ctx, runtime.RoleOdoo)
	if err == nil && odoo.State == runtime.ContainerRunning {
		result.URL = odooURL(odoo)
		records, err = b.readRecords(ctx, odoo)
	}
	if err != nil || odoo.State != runtime.ContainerRunning {
		// Provenance is a detail; the list stands without it.
		result.Warnings = append(result.Warnings, "dataset records could not be read; provenance is unknown")
	}
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return result, err
	}
	configured := b.cfg.Database.Name
	chosen, _ := defaultDatabase(configured, dbs)
	if configured != "" && chosen == "" {
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"database.name is %q, which does not exist; create it with: odooboat db create %s", configured, configured))
	}
	for _, d := range dbs {
		info := DatasetInfo{Name: d.Name, State: datasetState(d), Default: d.Name == chosen}
		if info.State == DatasetClosed {
			// Only a clone killed with SIGKILL, or a crashed host, leaves one.
			warning := fmt.Sprintf("database %q is closed to connections", d.Name)
			if config.ValidDatabaseName(d.Name) {
				// Another name could run something else once pasted.
				warning += fmt.Sprintf(`; reopen it with: odooboat psql -d postgres -- -c 'ALTER DATABASE "%s" ALLOW_CONNECTIONS true'`, d.Name)
			}
			result.Warnings = append(result.Warnings, warning)
		}
		if r, ok := records[d.Name]; ok && r.Origin.Kind != "" {
			info.Origin = &DatasetOrigin{Kind: r.Origin.Kind, Time: r.Origin.Time}
		}
		if d.AllowConnections {
			info.Series, err = b.databaseSeries(ctx, pg, d.Name)
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			if err != nil {
				// The other databases are still worth listing.
				result.Warnings = append(result.Warnings, fmt.Sprintf("the series of database %q could not be read: %v", d.Name, err))
			}
		}
		result.Databases = append(result.Databases, info)
	}
	return result, nil
}

// ErrNotConfirmed: a destructive operation was not confirmed (ADR 0011 A1).
var ErrNotConfirmed = errors.New("not confirmed")

const OperationDBDrop Operation = "db drop"

type DropDatabaseRequest struct {
	Selector Selector
	Name     string
	Wait     WaitOptions
	// Confirm is asked once, after the dataset is found and before any
	// change; nil or false means not confirmed. internal/app never reads a
	// terminal (ADR 0011 A1).
	Confirm  func(ctx context.Context, question string) (bool, error)
	Reporter Reporter
}

type DropDatabaseResult struct {
	Environment string `yaml:"environment" json:"environment"`
	Name        string `yaml:"name" json:"name"`
	// Removed lists the parts removed, in order: database, filestore,
	// dataset-record.
	Removed     []ResourceKind             `yaml:"removed" json:"removed"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

// dropScript closes the database to new connections, ends its sessions,
// then drops it; it works on PostgreSQL 12, which lacks DROP ... WITH
// (FORCE). A failed DROP leaves it closed, and db drop again finishes.
const dropScript = quiesceScript + `DROP DATABASE :"name";
`

// quiesceScript closes a database to new connections and ends its sessions;
// termination is asynchronous, so a caller that needs none waits for them.
const quiesceScript = `ALTER DATABASE :"name" ALLOW_CONNECTIONS false;
SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE datname = :'name' AND pid <> pg_backend_pid();
`

// readRecords reads every dataset record through the helper; an unreadable
// record is absent from the map.
func (b boundEnvironment) readRecords(ctx context.Context, odoo runtime.ContainerInfo) (map[string]datasetRecord, error) {
	var out, errOut bytes.Buffer
	result, err := b.containers.ExecContainer(ctx, odoo.ID, runtime.ExecRequest{
		Cmd:    []string{envspec.Entrypoint, "python", "-I", envspec.HelperPath, "records", "--dir", path.Dir(recordPath("x"))},
		Stdout: &out, Stderr: &errOut})
	if err != nil {
		return nil, err
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("%w: reading dataset records exited %d: %s", ErrDatabase, result.ExitCode, strings.TrimSpace(errOut.String()))
	}
	var report struct {
		Protocol int                        `json:"protocol"`
		Records  map[string]json.RawMessage `json:"records"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Protocol != helperProtocol {
		return nil, fmt.Errorf("%w: unreadable dataset records report", ErrDatabase)
	}
	records := map[string]datasetRecord{}
	for name, raw := range report.Records {
		var r datasetRecord
		if json.Unmarshal(raw, &r) == nil {
			records[name] = r
		}
	}
	return records, nil
}

func filestorePath(name string) string { return path.Join(envspec.DataDir, "filestore", name) }

func recordPath(name string) string {
	return path.Join(envspec.DataDir, "odooboat", "datasets", name+".json")
}

// pathExists tests path in container c.
func (b boundEnvironment) pathExists(ctx context.Context, c runtime.ContainerInfo, target string) (bool, error) {
	var errOut bytes.Buffer
	result, err := b.containers.ExecContainer(ctx, c.ID, runtime.ExecRequest{Cmd: []string{"test", "-e", target}, Stderr: &errOut})
	if err != nil {
		return false, err
	}
	switch result.ExitCode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	// Above 1, test itself failed: absence is not known.
	return false, fmt.Errorf("%w: checking %s exited %d: %s", ErrDatabase, target, result.ExitCode, strings.TrimSpace(errOut.String()))
}

// removePath removes target in container c, as the image's user.
func (b boundEnvironment) removePath(ctx context.Context, c runtime.ContainerInfo, target string) error {
	var errOut bytes.Buffer
	result, err := b.containers.ExecContainer(ctx, c.ID, runtime.ExecRequest{Cmd: []string{"rm", "-rf", "--", target}, Stderr: &errOut})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("%w: removing %s exited %d: %s", ErrDatabase, target, result.ExitCode, strings.TrimSpace(errOut.String()))
	}
	return nil
}

// DropDatabase removes a dataset: its database, its filestore and its
// record (ADR 0012 §8), under the environment lock and after confirmation.
func (s WorkspaceService) DropDatabase(ctx context.Context, req DropDatabaseRequest) (DropDatabaseResult, error) {
	result := DropDatabaseResult{Name: req.Name, Removed: []ResourceKind{}}
	if !config.ValidDatabaseName(req.Name) {
		return result, fmt.Errorf("%w: %q is not a valid database name; Odoo's rule is %s", ErrDatabase, req.Name, config.DatabaseNameRule)
	}
	// withEnvironment binds an unbound environment; a dataset operation
	// never does, so it checks first (ADR 0012 §1).
	o, err := s.observeBinding(req.Selector)
	if err != nil {
		return result, err
	}
	if !o.bound {
		return result, WithHint(fmt.Errorf("%w: environment %q has never been started", ErrNotRunning, o.cfg.EnvironmentName),
			"run odooboat up")
	}
	tracker := newTracker(req.Reporter)
	err = s.withEnvironment(ctx, req.Selector, OperationDBDrop, req.Wait, req.Reporter, func(ctx context.Context, env LockedEnvironment) error {
		result.Environment, result.Preferences = env.Name, env.Preferences
		b, err := boundFromLocked(env)
		if err != nil {
			return err
		}
		pg, err := b.running(ctx, runtime.RolePostgres)
		if err != nil {
			return err
		}
		odoo, err := b.running(ctx, runtime.RoleOdoo)
		if err != nil {
			return err
		}

		parts, err := b.datasetParts(ctx, pg, odoo, req.Name)
		if err != nil {
			return err
		}
		if parts.none() {
			return WithHint(fmt.Errorf("%w: environment %q has no database %q", ErrDatabase, env.Name, req.Name), "odooboat db list")
		}

		if req.Confirm == nil {
			return fmt.Errorf("%w: dropping %q needs a confirmation", ErrNotConfirmed, req.Name)
		}
		confirmed, err := req.Confirm(ctx, fmt.Sprintf("Drop database %q and its filestore?", req.Name))
		if err != nil {
			return err
		}
		if !confirmed {
			return fmt.Errorf("%w: database %q was not dropped", ErrNotConfirmed, req.Name)
		}
		removed, err := b.dropDataset(ctx, pg, odoo, req.Name, parts, tracker, "")
		result.Removed = append(result.Removed, removed...)
		return err
	})
	return result, err
}

// datasetParts are the parts of a dataset that exist.
type datasetParts struct{ database, filestore, record bool }

func (p datasetParts) none() bool { return !p.database && !p.filestore && !p.record }

func (b boundEnvironment) datasetParts(ctx context.Context, pg, odoo runtime.ContainerInfo, name string) (datasetParts, error) {
	var parts datasetParts
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return parts, err
	}
	parts.database = slices.ContainsFunc(dbs, func(d databaseInfo) bool { return d.Name == name })
	if parts.filestore, err = b.pathExists(ctx, odoo, filestorePath(name)); err != nil {
		return parts, err
	}
	parts.record, err = b.pathExists(ctx, odoo, recordPath(name))
	return parts, err
}

// dropDataset removes the parts of dataset name that exist, in order:
// database, filestore, record (ADR 0012 §8). It asks nothing; a failure
// after a removal is partial and says how to finish. Its steps go under
// parent ("" for top-level steps).
func (b boundEnvironment) dropDataset(ctx context.Context, pg, odoo runtime.ContainerInfo, name string, parts datasetParts, tracker *tracker, parent string) ([]ResourceKind, error) {
	removed := []ResourceKind{}
	var done []ResourceReport
	remove := func(kind ResourceKind, present bool, do func() error) error {
		if !present {
			return nil
		}
		run := tracker.start(parent, StepRemove, Subject{Kind: kind, Name: name})
		err := do()
		run.finish(ctx, err)
		if err != nil {
			// partial's default hint names up, which never finishes a drop.
			if Hint(err) == "" {
				err = WithHint(err, "run odooboat db drop "+name+" again to finish, once the cause is fixed")
			}
			return partial(err, done)
		}
		removed = append(removed, kind)
		done = append(done, ResourceReport{Name: string(kind), Action: ActionRemoved})
		return nil
	}
	if err := remove(ResourceDatabase, parts.database, func() error {
		script := dropScript
		if strings.HasPrefix(name, "ob-restore-") {
			script += dropLoaderScript // an interrupted restore leaves its role
		}
		_, err := b.runSQL(ctx, pg, maintenanceDatabase, script, map[string]string{"name": name})
		if err != nil && b.closedNow(ctx, pg, name) {
			err = fmt.Errorf("%w; database %q is left closed to connections", err, name)
		}
		return err
	}); err != nil {
		return removed, err
	}
	if err := remove(ResourceFilestore, parts.filestore, func() error { return b.removePath(ctx, odoo, filestorePath(name)) }); err != nil {
		return removed, err
	}
	return removed, remove(ResourceDatasetRecord, parts.record, func() error { return b.removePath(ctx, odoo, recordPath(name)) })
}

// boundFromLocked views a locked environment as a bound one, to share the
// helpers of the unlocked access commands.
func boundFromLocked(env LockedEnvironment) (boundEnvironment, error) {
	containers, ok := env.Engine.(runtime.ContainerStore)
	if !ok || !env.Engine.Capabilities().Has(runtime.CapLabelsFilter) {
		return boundEnvironment{}, fmt.Errorf("%w: runtime connection %q does not list containers by labels",
			ErrRuntimeUnsupported, env.Binding.Connection.Alias)
	}
	return boundEnvironment{
		observedBinding: observedBinding{cfg: env.Config, binding: env.Binding, workspaceID: env.WorkspaceID, bound: true},
		engine:          env.Engine, containers: containers,
	}, nil
}

// closedNow reports whether database name exists and refuses connections,
// as a failed drop may leave it; false when that cannot be read.
func (b boundEnvironment) closedNow(ctx context.Context, pg runtime.ContainerInfo, name string) bool {
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(dbs, func(d databaseInfo) bool { return d.Name == name && !d.AllowConnections })
}
