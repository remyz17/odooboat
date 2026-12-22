package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

const OperationDBCreate Operation = "db create"

// helperProtocol is the report protocol of the helper this binary embeds.
const helperProtocol = 1

// DatasetCreateOptions are odooboat's own creation options, stable across
// series (ADR 0012 §5). Zero values take the defaults.
type DatasetCreateOptions struct {
	Modules  []string
	Demo     bool
	Language string
	Country  string
	Login    string
	Password string
}

// withDefaults fills ADR 0012 §5's defaults; base is always installed.
func (o DatasetCreateOptions) withDefaults() DatasetCreateOptions {
	out := o
	out.Modules = []string{"base"}
	for _, m := range o.Modules {
		if !slices.Contains(out.Modules, m) {
			out.Modules = append(out.Modules, m)
		}
	}
	if out.Language == "" {
		out.Language = "en_US"
	}
	if out.Login == "" {
		out.Login = "admin"
	}
	if out.Password == "" {
		out.Password = "admin"
	}
	return out
}

// validate refuses options that could never be applied, before any change.
func (o DatasetCreateOptions) validate() error {
	for _, m := range o.Modules {
		if !config.ValidModuleName(m) {
			return fmt.Errorf("%w: module %q: module names must match %s", ErrDatabase, m, config.ModuleNameRule)
		}
	}
	if o.Country != "" && !config.ValidCountry(o.Country) {
		return fmt.Errorf("%w: country %q must be two letters, such as BE", ErrDatabase, o.Country)
	}
	return nil
}

type CreateDatabaseRequest struct {
	Selector Selector
	Name     string
	Options  DatasetCreateOptions
	// OdooArgs reach the module installation as is, without any guarantee
	// across series.
	OdooArgs []string
	Wait     WaitOptions
	Reporter Reporter
}

// CreateDatabaseResult never carries the password.
type CreateDatabaseResult struct {
	Environment string                     `yaml:"environment" json:"environment"`
	Name        string                     `yaml:"name" json:"name"`
	Series      string                     `yaml:"series" json:"series"`
	URL         string                     `yaml:"url,omitempty" json:"url,omitempty"`
	Modules     []string                   `yaml:"modules" json:"modules"`
	Demo        bool                       `yaml:"demo" json:"demo"`
	Language    string                     `yaml:"language" json:"language"`
	Country     string                     `yaml:"country,omitempty" json:"country,omitempty"`
	Login       string                     `yaml:"login" json:"login"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

// datasetRecord is the metadata record of ADR 0012 §3.
type datasetRecord struct {
	Schema      int                `json:"schema"`
	Origin      recordOrigin       `json:"origin"`
	Odooboat    string             `json:"odooboat"`
	Series      string             `json:"series"`
	Neutralized *recordNeutralized `json:"neutralized"`
	// Formats are the detected formats of a restore's files.
	Formats []string `json:"formats,omitempty"`
}

type recordOrigin struct {
	Kind   string    `json:"kind"`
	Source string    `json:"source,omitempty"`
	Time   time.Time `json:"time"`
}

type recordNeutralized struct {
	Time time.Time `json:"time"`
}

// stagingRoleScript creates the preparation role when it is missing (ADR
// 0012 A1.1). The role cannot log in.
const stagingRoleScript = `SELECT NOT EXISTS (SELECT FROM pg_roles WHERE rolname = :'role') AS missing \gset
\if :missing
CREATE ROLE :"role" NOLOGIN;
\endif
`

// publishScript hands a prepared database to Odoo: its last change.
const publishScript = `ALTER DATABASE :"name" OWNER TO :"owner";
`

// recordWriteScript writes stdin to $1/$2.json through a temporary file in
// the same directory, so a reader never sees half a record.
const recordWriteScript = `set -e; mkdir -p "$1"; t=$(mktemp "$1/.$2.XXXXXX"); cat > "$t"; mv -f "$t" "$1/$2.json"`

// helperCreateRequest is the helper create command's stdin.
type helperCreateRequest struct {
	Name     string   `json:"name"`
	Modules  []string `json:"modules"`
	Demo     bool     `json:"demo"`
	Language string   `json:"language"`
	Country  *string  `json:"country"`
	Login    string   `json:"login"`
	Password string   `json:"password"`
	OdooArgs []string `json:"odoo_args"`
}

type helperReport struct {
	Protocol int      `json:"protocol"`
	OK       bool     `json:"ok"`
	Series   string   `json:"series"`
	Problems []string `json:"problems"`
}

// CreateDatabase creates a dataset with odooboat's options, hidden from
// Odoo until it is verified, then publishes it and writes its record (ADR
// 0012 §5, A2, A3).
func (s WorkspaceService) CreateDatabase(ctx context.Context, req CreateDatabaseRequest) (CreateDatabaseResult, error) {
	opts := req.Options.withDefaults()
	result := CreateDatabaseResult{Name: req.Name, Modules: opts.Modules, Demo: opts.Demo, Language: opts.Language,
		Country: opts.Country, Login: opts.Login}
	if err := validDatasetName(req.Name); err != nil {
		return result, err
	}
	if err := opts.validate(); err != nil {
		return result, err
	}
	o, err := s.observeBinding(req.Selector)
	if err != nil {
		return result, err
	}
	if !o.bound {
		return result, WithHint(fmt.Errorf("%w: environment %q has never been started", ErrNotRunning, o.cfg.EnvironmentName),
			"run odooboat up")
	}
	tracker := newTracker(req.Reporter)
	err = s.withEnvironment(ctx, req.Selector, OperationDBCreate, req.Wait, req.Reporter, func(ctx context.Context, env LockedEnvironment) error {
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
		result.URL = odooURL(odoo)
		result.Series, err = s.createDataset(ctx, b, pg, odoo, req.Name, opts, req.OdooArgs, tracker)
		return err
	})
	return result, err
}

// validDatasetName applies Odoo's rule and refuses reserved prefixes, which
// name throwaway and in-progress datasets.
func validDatasetName(name string) error {
	if !config.ValidDatabaseName(name) {
		return fmt.Errorf("%w: %q is not a valid database name; Odoo's rule is %s", ErrDatabase, name, config.DatabaseNameRule)
	}
	if prefix := config.ReservedDatabasePrefix(name); prefix != "" {
		return fmt.Errorf("%w: %q starts with the reserved prefix %q", ErrDatabase, name, prefix)
	}
	return nil
}

// createDataset creates dataset name in a running environment, under the
// caller's lock, and returns its series. opts carries the defaults
// already. A failure removes what it created; an interruption leaves the
// database in preparation.
func (s WorkspaceService) createDataset(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo,
	name string, opts DatasetCreateOptions, odooArgs []string, t *tracker) (string, error) {
	run, series, err := s.prepareDataset(ctx, b, pg, odoo, name, opts, odooArgs, t)
	if err != nil {
		return "", err
	}
	if _, err := b.runSQL(ctx, pg, maintenanceDatabase, publishScript,
		map[string]string{"name": name, "owner": envspec.PostgresUser}); err != nil {
		run.finish(ctx, err)
		return "", b.cleanUpCreation(ctx, pg, odoo, name, err, t)
	}
	if err := b.writeRecord(ctx, odoo, name, datasetRecord{
		Schema: 1, Origin: recordOrigin{Kind: "created", Time: time.Now().UTC()}, Odooboat: s.version, Series: series,
	}); err != nil {
		// The dataset is published and usable; only its provenance is lost.
		run.finish(ctx, err)
		return series, WithHint(fmt.Errorf("database %q was created, but its record could not be written: %w", name, err),
			"db list will show its provenance as unknown")
	}
	run.finishAs(OutcomeDone)
	return series, nil
}

// prepareDataset creates dataset name, hidden from Odoo, up to its
// publication, and returns its series and the create step, still open. On
// an error the step is finished, and what was created is removed unless
// ctx was cancelled.
func (s WorkspaceService) prepareDataset(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo,
	name string, opts DatasetCreateOptions, odooArgs []string, t *tracker) (*stepRun, string, error) {
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return nil, "", err
	}
	if i := slices.IndexFunc(dbs, func(d databaseInfo) bool { return d.Name == name }); i >= 0 {
		state := ""
		if st := datasetState(dbs[i]); st != DatasetReady {
			state = " (" + string(st) + ")"
		}
		return nil, "", WithHint(fmt.Errorf("%w: database %q already exists%s", ErrConflict, name, state), "odooboat db list")
	}
	// A stale filestore or record would be taken for the new dataset's.
	parts, err := b.datasetParts(ctx, pg, odoo, name)
	if err != nil {
		return nil, "", err
	}
	if !parts.none() {
		if _, err := b.dropDataset(ctx, pg, odoo, name, parts, t); err != nil {
			return nil, "", err
		}
	}
	if _, err := b.runSQL(ctx, pg, maintenanceDatabase, stagingRoleScript, map[string]string{"role": envspec.StagingRole}); err != nil {
		return nil, "", err
	}

	run := t.start("", StepCreate, Subject{Kind: ResourceDatabase, Name: name})
	report, log, err := b.runCreateHelper(ctx, odoo, name, opts, odooArgs)
	if ctx.Err() != nil {
		run.finish(ctx, ctx.Err())
		return nil, "", leftInPreparation("creation", name, ctx.Err())
	}
	if err != nil {
		run.finish(ctx, err)
		err = b.cleanUpCreation(ctx, pg, odoo, name, err, t)
		if log != "" {
			err = fmt.Errorf("%w\nlast lines of Odoo's log:\n%s", err, log)
		}
		return nil, "", err
	}
	return run, report.Series, nil
}

// runCreateHelper runs the helper create command and returns its report;
// an error carries why the creation failed, and log the last lines of
// Odoo's log when the helper reported problems.
func (b boundEnvironment) runCreateHelper(ctx context.Context, odoo runtime.ContainerInfo, name string,
	opts DatasetCreateOptions, odooArgs []string) (report helperReport, log string, err error) {
	request := helperCreateRequest{Name: name, Modules: opts.Modules, Demo: opts.Demo, Language: opts.Language,
		Login: opts.Login, Password: opts.Password, OdooArgs: append([]string{}, odooArgs...)}
	if opts.Country != "" {
		request.Country = &opts.Country
	}
	body, err := json.Marshal(request)
	if err != nil {
		return helperReport{}, "", err
	}
	stdout, log, exit, err := b.runHelperSession(ctx, odoo, []string{"create",
		"--config", path.Join(envspec.RunDir, envspec.ConfFile), "--staging-role", envspec.StagingRole}, body)
	if err != nil {
		return helperReport{}, "", err
	}
	if json.Unmarshal(bytes.TrimSpace(stdout), &report) != nil || report.Protocol != helperProtocol {
		return helperReport{}, "", fmt.Errorf("%w: creation of database %q failed: helper exited %d without a report: %s",
			ErrDatabase, name, exit, log)
	}
	if !report.OK || exit != 0 {
		problems := report.Problems
		if len(problems) == 0 {
			problems = []string{fmt.Sprintf("helper exited %d", exit)}
		}
		return report, log, fmt.Errorf("%w: creation of database %q failed: %s", ErrDatabase, name, strings.Join(problems, "; "))
	}
	return report, "", nil
}

// runHelperSession runs a helper command in the odoo container as a
// session, so a cancelled ctx signals it (ADR 0010 §7). It returns its
// stdout, the last lines of its stderr, and its exit code.
func (b boundEnvironment) runHelperSession(ctx context.Context, odoo runtime.ContainerInfo, args []string, stdin []byte) ([]byte, string, int, error) {
	store, ok := b.engine.(runtime.SessionStore)
	if !ok {
		return nil, "", 0, fmt.Errorf("%w: runtime connection %q cannot run commands in containers",
			ErrRuntimeUnsupported, b.binding.Connection.Alias)
	}
	var stdout bytes.Buffer
	stderr := &lastLines{max: 50}
	cmd := append([]string{envspec.Entrypoint, "python", "-I", envspec.HelperPath}, args...)
	s := Session{Stdout: &stdout, Stderr: stderr}
	if stdin != nil {
		s.Stdin = bytes.NewReader(stdin)
	}
	result, err := runSession(ctx, store, odoo.ID, runtime.ExecRequest{Cmd: cmd}, s)
	if err != nil {
		return nil, "", 0, err
	}
	return stdout.Bytes(), stderr.String(), result.ExitCode, nil
}

// leftInPreparation is the error of an operation interrupted after it
// created name, hidden: nothing is cleaned up.
func leftInPreparation(what, name string, cause error) error {
	return WithHint(fmt.Errorf("%s of database %q was interrupted; it is left in preparation: %w", what, name, cause),
		"run odooboat db drop "+name+" to remove it")
}

// cleanUpCreation removes what a failed creation made: it holds no user
// data (ADR 0012 §5), so nothing is asked.
func (b boundEnvironment) cleanUpCreation(ctx context.Context, pg, odoo runtime.ContainerInfo, name string, cause error, t *tracker) error {
	parts, err := b.datasetParts(ctx, pg, odoo, name)
	if err == nil {
		_, err = b.dropDataset(ctx, pg, odoo, name, parts, t)
	}
	if err != nil {
		return fmt.Errorf("%w; removing the partial database: %w", cause, err)
	}
	return fmt.Errorf("%w; the partial database was removed", cause)
}

// writeRecord writes dataset name's record in the odoo container.
func (b boundEnvironment) writeRecord(ctx context.Context, odoo runtime.ContainerInfo, name string, record datasetRecord) error {
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	var errOut bytes.Buffer
	result, err := b.containers.ExecContainer(ctx, odoo.ID, runtime.ExecRequest{
		Cmd:   []string{"sh", "-c", recordWriteScript, "sh", path.Dir(recordPath(name)), name},
		Stdin: bytes.NewReader(append(body, '\n')), Stderr: &errOut})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("%w: writing the record of %q exited %d: %s", ErrDatabase, name, result.ExitCode, strings.TrimSpace(errOut.String()))
	}
	return nil
}

// lastLines keeps the last max lines written to it, bounded in memory.
type lastLines struct {
	max   int
	lines []string
	part  []byte
}

func (l *lastLines) Write(p []byte) (int, error) {
	l.part = append(l.part, p...)
	for {
		i := bytes.IndexByte(l.part, '\n')
		if i < 0 {
			break
		}
		l.push(string(l.part[:i]))
		l.part = l.part[i+1:]
	}
	if len(l.part) > 64<<10 {
		l.push(string(l.part))
		l.part = nil
	}
	return len(p), nil
}

func (l *lastLines) push(line string) {
	l.lines = append(l.lines, line)
	if len(l.lines) > l.max {
		l.lines = l.lines[len(l.lines)-l.max:]
	}
}

func (l *lastLines) String() string {
	lines := slices.Clone(l.lines)
	if len(l.part) > 0 {
		lines = append(lines, string(l.part))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
