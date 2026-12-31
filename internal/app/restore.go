package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/dataset/archive"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

const OperationDBRestore Operation = "db restore"

type RestoreDatabaseRequest struct {
	Selector  Selector
	Name      string
	File      string
	Filestore string
	Replace   bool
	// NoNeutralize and KeepIdentity skip the two adaptations of a restore
	// (ADR 0012 §7, A1.2).
	NoNeutralize bool
	KeepIdentity bool
	// Confirm is asked once when NAME exists and Replace is set; nil or
	// false means not confirmed (ADR 0011 A1).
	Confirm  func(ctx context.Context, question string) (bool, error)
	Wait     WaitOptions
	Reporter Reporter
}

type RestoreDatabaseResult struct {
	Environment string `yaml:"environment" json:"environment"`
	Name        string `yaml:"name" json:"name"`
	Series      string `yaml:"series" json:"series"`
	URL         string `yaml:"url,omitempty" json:"url,omitempty"`
	// Source names the files restored, by base name, as the record does.
	Source  string   `yaml:"source" json:"source"`
	Formats []string `yaml:"formats" json:"formats"`
	// Filestore is false when the dataset was restored with an empty one.
	Filestore   bool                       `yaml:"filestore" json:"filestore"`
	Neutralized bool                       `yaml:"neutralized" json:"neutralized"`
	Replaced    bool                       `yaml:"replaced" json:"replaced"`
	Identity    string                     `yaml:"identity" json:"identity"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

const renameScript = `ALTER DATABASE :"from" RENAME TO :"to";
`

// createLoaderScript creates the role that loads one backup, then its
// database, of the same name. The database never belongs to the loader, so
// it stays hidden from Odoo, and Odoo's role is a member of the loader, so
// that it can take over what the backup creates (ADR 0015 §3).
const createLoaderScript = `CREATE ROLE :"name" LOGIN;
GRANT :"name" TO :"odoo";
` + emptyDatabaseScript

// reassignScript runs in the restored database, as Odoo's role.
const reassignScript = `REASSIGN OWNED BY :"loader" TO :"odoo";
DROP OWNED BY :"loader";
`

const dropLoaderScript = `DROP ROLE IF EXISTS :"name";
`

// filestoreExtractScript extracts the tar on stdin into $1, as the
// container user, whatever owners and modes the tar names.
const filestoreExtractScript = `mkdir -p "$1" && tar -x --no-same-owner --no-same-permissions -C "$1"`

// restorePlan is what the host learned about the files before the lock.
type restorePlan struct {
	db        archive.Database
	filestore archive.Format // "" when none was given
	formats   []string
}

// RestoreDatabase restores a dataset beside, hidden, adapts it, then
// replaces NAME (ADR 0012 §7, A1, A2.4). Every refusal that the files
// allow happens on the host before any change.
func (s WorkspaceService) RestoreDatabase(ctx context.Context, req RestoreDatabaseRequest) (RestoreDatabaseResult, error) {
	result := RestoreDatabaseResult{Name: req.Name, Formats: []string{}, Identity: "new"}
	if req.KeepIdentity {
		result.Identity = "kept"
	}
	if err := validDatasetName(req.Name); err != nil {
		return result, err
	}
	o, err := s.observeBinding(req.Selector)
	if err != nil {
		return result, err
	}
	plan, err := planRestore(req, o.cfg)
	if err != nil {
		return result, err
	}
	result.Formats, result.Source = plan.formats, restoreSource(req)
	if !o.bound {
		return result, WithHint(fmt.Errorf("%w: environment %q has never been started", ErrNotRunning, o.cfg.EnvironmentName),
			"run odooboat up")
	}
	tracker := newTracker(req.Reporter)
	err = s.withEnvironment(ctx, req.Selector, OperationDBRestore, req.Wait, req.Reporter, func(ctx context.Context, env LockedEnvironment) error {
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
		return s.restoreDataset(ctx, b, pg, odoo, req, plan, &result, tracker)
	})
	return result, err
}

// planRestore detects and checks the files on the host.
func planRestore(req RestoreDatabaseRequest, cfg config.ResolvedConfig) (restorePlan, error) {
	var plan restorePlan
	db, err := archive.DetectDatabase(req.File)
	if err != nil {
		return plan, fmt.Errorf("%w: reading %s: %w", ErrDatabase, req.File, err)
	}
	if err := db.Supported(); err != nil {
		return plan, fmt.Errorf("%w: %w", ErrDatabase, err)
	}
	plan.db, plan.formats = db, []string{string(db.Format)}
	switch db.Format {
	case archive.OdooZip:
		if req.Filestore != "" {
			return plan, fmt.Errorf("%w: --filestore cannot be used with an Odoo zip, which carries its own filestore", ErrDatabase)
		}
		if m := db.Manifest; m != nil && m.MajorVersion != cfg.OdooVersion {
			return plan, WithHint(fmt.Errorf("%w: the backup is Odoo %s; environment %q runs %s",
				ErrIncompatibleData, m.MajorVersion, cfg.EnvironmentName, cfg.OdooVersion),
				"odooboat does not migrate datasets between series")
		}
		if cfg.Postgres == 12 {
			return plan, WithHint(fmt.Errorf("%w: an Odoo zip holds plain SQL, which PostgreSQL 12's psql cannot restore safely (no \\restrict)",
				ErrDatabase), "configure PostgreSQL 13 or later")
		}
		z, err := archive.OpenOdooZip(db.Path)
		if err != nil {
			return plan, fmt.Errorf("%w: %w", ErrDatabase, err)
		}
		defer z.Close()
		if err := archive.CheckOdooZipFilestore(z.Filestore()); err != nil {
			return plan, fmt.Errorf("%w: %w", ErrDatabase, err)
		}
	case archive.PgCustom:
		if err := archive.CheckArchive(db.Archive, cfg.Postgres); err != nil {
			return plan, fmt.Errorf("%w: %w", ErrDatabase, err)
		}
	}
	if req.Filestore != "" {
		format, err := archive.DetectFilestore(req.Filestore)
		if err != nil {
			return plan, fmt.Errorf("%w: reading %s: %w", ErrDatabase, req.Filestore, err)
		}
		if format == archive.Unknown {
			return plan, fmt.Errorf("%w: %s is not a filestore directory, zip, tar or tar.gz", ErrDatabase, req.Filestore)
		}
		if err := archive.CheckFilestore(format, req.Filestore); err != nil {
			return plan, fmt.Errorf("%w: %w", ErrDatabase, err)
		}
		plan.filestore = format
		plan.formats = append(plan.formats, string(format))
	}
	return plan, nil
}

func (s WorkspaceService) restoreDataset(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo,
	req RestoreDatabaseRequest, plan restorePlan, result *RestoreDatabaseResult, t *tracker) error {
	extensions, err := b.backupExtensions(ctx, pg, plan.db)
	if err != nil {
		return err
	}
	if err := refuseExtensions(b.cfg.Postgres, extensions); err != nil {
		return err
	}
	prepared := preparedExtensions(b.cfg.Postgres, extensions, b.cfg.PostgresExtensions)
	if slices.Contains(prepared, config.ExtensionVector) {
		if err := b.requireVector(ctx, pg); err != nil {
			return err
		}
	}
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return err
	}
	exists := slices.ContainsFunc(dbs, func(d databaseInfo) bool { return d.Name == req.Name })
	if exists {
		if !req.Replace {
			return WithHint(fmt.Errorf("%w: database %q already exists", ErrConflict, req.Name), "add --replace to overwrite it")
		}
		if req.Confirm == nil {
			return fmt.Errorf("%w: replacing %q needs a confirmation", ErrNotConfirmed, req.Name)
		}
		ok, err := req.Confirm(ctx, fmt.Sprintf("Replace database %q with the content of %s?", req.Name, filepath.Base(req.File)))
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: database %q was not replaced", ErrNotConfirmed, req.Name)
		}
	}
	if !exists {
		// A stale filestore or record would be taken for the restored
		// dataset's, or block moving its filestore into place.
		parts, err := b.datasetParts(ctx, pg, odoo, req.Name)
		if err != nil {
			return err
		}
		if !parts.none() {
			if _, err := b.dropDataset(ctx, pg, odoo, req.Name, parts, t, ""); err != nil {
				return err
			}
		}
	}
	tmp, err := reservedName(config.ReservedDatabasePrefixes[1], dbs)
	if err != nil {
		return err
	}
	run := t.start("", StepCreate, Subject{Kind: ResourceDatabase, Name: req.Name})
	fail := func(cause error) error {
		if ctx.Err() != nil {
			if !errors.Is(cause, ErrTerminationUnconfirmed) {
				cause = ctx.Err()
			}
			cause = leftInPreparation("restore", tmp, cause)
		} else {
			cause = b.cleanUpCreation(ctx, pg, odoo, tmp, cause, t, run.id())
		}
		run.finish(ctx, cause)
		return cause
	}

	if _, err := b.runSQL(ctx, pg, maintenanceDatabase, createLoaderScript,
		map[string]string{"name": tmp, "odoo": envspec.PostgresUser, "role": envspec.StagingRole}); err != nil {
		if ctx.Err() == nil {
			// Without the database, no drop would remove the role.
			if _, derr := b.runSQL(ctx, pg, maintenanceDatabase, dropLoaderScript, map[string]string{"name": tmp}); derr != nil {
				err = fmt.Errorf("%w; removing its role: %w", err, derr)
			}
		}
		return fail(err)
	}
	if err := b.prepareDatabase(ctx, pg, tmp, tmp, prepared); err != nil {
		return fail(err)
	}
	err = run.phase(ctx, StepLoad, ResourceDatabase, req.Name, func(m *meter) error {
		if err := b.loadDatabase(ctx, pg, tmp, plan.db, extensions, m); err != nil {
			return err
		}
		if _, err := b.runSQL(ctx, pg, tmp, reassignScript, map[string]string{"loader": tmp, "odoo": envspec.PostgresUser}); err != nil {
			return err
		}
		_, err := b.runSQL(ctx, pg, maintenanceDatabase, dropLoaderScript, map[string]string{"name": tmp})
		return err
	})
	if err != nil {
		return fail(err)
	}
	if plan.hasFilestore() {
		err := run.phase(ctx, StepLoad, ResourceFilestore, req.Name, func(m *meter) error {
			files, err := b.loadFilestore(ctx, odoo, tmp, req, plan, m)
			result.Filestore = files > 0
			return err
		})
		if err != nil {
			return fail(err)
		}
	}
	series, err := b.databaseSeries(ctx, pg, tmp)
	switch {
	case err != nil:
		return fail(err)
	case series == "":
		return fail(fmt.Errorf("%w: the restored database is not an Odoo database", ErrIncompatibleData))
	case series != b.cfg.OdooVersion:
		return fail(WithHint(fmt.Errorf("%w: the restored database is Odoo %s; environment %q runs %s",
			ErrIncompatibleData, series, b.cfg.EnvironmentName, b.cfg.OdooVersion), "odooboat does not migrate datasets between series"))
	}
	result.Series = series
	ranNeutralize := false
	if neutralize, reset := !req.NoNeutralize, !req.KeepIdentity; neutralize || reset {
		var report adaptReport
		var log string
		err := run.phase(ctx, StepAdapt, ResourceDatabase, req.Name, func(*meter) (err error) {
			report, log, err = b.runAdaptHelper(ctx, odoo, tmp, neutralize, reset)
			return err
		})
		if err != nil {
			err = fail(err)
			if log != "" && ctx.Err() == nil {
				err = fmt.Errorf("%w\nlast lines of Odoo's log:\n%s", err, log)
			}
			return err
		}
		ranNeutralize = report.Neutralized
	}
	if result.Neutralized, err = b.databaseNeutralized(ctx, pg, tmp); err != nil {
		return fail(err)
	}

	// From here on, the restored data is never removed by failure handling,
	// and a failure says what already completed (ADR 0012 §7).
	publish := t.start(run.id(), StepPublish, Subject{Kind: ResourceDatabase, Name: req.Name})
	var done []ResourceReport
	keep := func(err error, where string) error {
		if result.Replaced {
			err = fmt.Errorf("%w; the previous database %q was removed", err, req.Name)
		}
		run.finish(ctx, err)
		return partial(WithHint(err, where), done)
	}
	inTmp := fmt.Sprintf("the restored data is in %s, still hidden from Odoo; remove it with odooboat db drop %s, or restore again once the cause is fixed", tmp, tmp)
	if exists {
		parts, err := b.datasetParts(ctx, pg, odoo, req.Name)
		var removed []ResourceKind
		if err == nil {
			removed, err = b.dropDataset(ctx, pg, odoo, req.Name, parts, t, publish.id())
		}
		for _, kind := range removed {
			done = append(done, ResourceReport{Name: req.Name + " " + string(kind), Action: ActionRemoved})
		}
		if err != nil {
			return keep(err, inTmp)
		}
		result.Replaced = true
	}
	if _, err := b.runSQL(ctx, pg, maintenanceDatabase, renameScript, map[string]string{"from": tmp, "to": req.Name}); err != nil {
		return keep(err, inTmp)
	}
	done = append(done, ResourceReport{Name: tmp + " renamed to " + req.Name, Action: ActionReplaced})
	hidden := fmt.Sprintf("the restored data is in %s, still hidden from Odoo", req.Name)
	if has, err := b.pathExists(ctx, odoo, filestorePath(tmp)); err != nil {
		return keep(err, hidden)
	} else if has {
		if err := b.moveFilestore(ctx, odoo, tmp, req.Name); err != nil {
			return keep(err, hidden)
		}
	}
	if _, err := b.runSQL(ctx, pg, maintenanceDatabase, publishScript, map[string]string{"name": req.Name, "owner": envspec.PostgresUser}); err != nil {
		return keep(err, hidden)
	}
	record := datasetRecord{Schema: 1, Origin: recordOrigin{Kind: "restored", Source: result.Source, Time: time.Now().UTC()},
		Odooboat: s.version, Series: series, Formats: plan.formats}
	if ranNeutralize {
		record.Neutralized = &recordNeutralized{Time: record.Origin.Time}
	}
	if err := b.writeRecord(ctx, odoo, req.Name, record); err != nil {
		return keep(fmt.Errorf("database %q was restored, but its record could not be written: %w", req.Name, err),
			"db list will show its provenance as unknown")
	}
	run.finishAs(OutcomeDone)
	return nil
}

// restoreSource names the restored files by base name (ADR 0012 §3: no
// host paths).
func restoreSource(req RestoreDatabaseRequest) string {
	source := filepath.Base(req.File)
	if req.Filestore != "" {
		source += " + " + filepath.Base(req.Filestore)
	}
	return source
}

// refuseExtensions refuses a backup that needs an extension the role
// loading it may not create (ADR 0015 §3). On PostgreSQL 12 the extensions
// are created before the load, when only the public schema exists.
func refuseExtensions(major int, extensions []archive.Extension) error {
	refused := archive.RefusedExtensions(major, extensions)
	if len(refused) == 0 {
		for _, e := range extensions {
			if major < 13 && e.Name != "plpgsql" && e.Schema != "public" {
				return WithHint(fmt.Errorf("%w: the backup has the PostgreSQL extension %s in schema %q; on PostgreSQL %d, only the public schema is supported",
					ErrIncompatibleData, e.Name, e.Schema, major), "configure PostgreSQL 13 or later")
			}
			// Its tables name the schema of vector's type (ADR 0016 §4).
			if e.Name == config.ExtensionVector && e.Schema != "public" {
				return WithHint(fmt.Errorf("%w: the backup has the PostgreSQL extension vector in schema %q; only the public schema is supported",
					ErrIncompatibleData, e.Schema), "run ALTER EXTENSION vector SET SCHEMA public in the source database, then make the backup again")
			}
		}
		return nil
	}
	noun := "extension"
	if len(refused) > 1 {
		noun = "extensions"
	}
	return WithHint(fmt.Errorf("%w: the backup needs the PostgreSQL %s %s, which only a superuser can create",
		ErrIncompatibleData, noun, strings.Join(refused, ", ")),
		"drop it from the source database, if nothing uses it, then make the backup again")
}

const vectorAvailableScript = `SELECT EXISTS (SELECT FROM pg_available_extensions WHERE name = 'vector');
`

// requireVector refuses a server whose container is still the one of an
// earlier build, without pgvector's files: only up replaces it.
func (b boundEnvironment) requireVector(ctx context.Context, pg runtime.ContainerInfo) error {
	out, err := b.runSQL(ctx, pg, maintenanceDatabase, vectorAvailableScript, nil)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "t" {
		return nil
	}
	return WithHint(fmt.Errorf("%w: the running PostgreSQL server does not have the extension vector, which the restored database needs", ErrDatabase),
		"run odooboat up --pull, then restore again")
}

// preparedExtensions are the extensions to create before the load: pg_trgm,
// as Odoo does, unless the backup has it in another schema, which its
// indexes then name; unaccent only when the backup has it, because its presence
// changes how Odoo searches, and because pg_dump does not keep the change
// Odoo makes to its function; vector when the backup has it or the project asks
// for it, because only a superuser may create it (ADR 0016 §3). The loader
// creates the others, except on PostgreSQL 12, which lets no limited role
// create one.
func preparedExtensions(major int, backup []archive.Extension, requested []string) []string {
	var names []string
	if !slices.ContainsFunc(backup, func(e archive.Extension) bool { return e.Name == "pg_trgm" && e.Schema != "public" }) {
		names = append(names, "pg_trgm")
	}
	for _, e := range backup {
		if e.Name == "plpgsql" || slices.Contains(names, e.Name) {
			continue
		}
		if major < 13 || e == (archive.Extension{Name: "unaccent", Schema: "public"}) {
			names = append(names, e.Name)
		}
	}
	if slices.Contains(requested, config.ExtensionVector) || hasVector(backup) {
		names = append(names, config.ExtensionVector)
	}
	return names
}

func hasVector(backup []archive.Extension) bool {
	return slices.ContainsFunc(backup, func(e archive.Extension) bool { return e.Name == config.ExtensionVector })
}

// backupExtensions lists the extensions the database part creates. Only
// pg_restore reads a custom archive, so it runs in the postgres container;
// the pre-data section holds no rows.
func (b boundEnvironment) backupExtensions(ctx context.Context, pg runtime.ContainerInfo, db archive.Database) ([]archive.Extension, error) {
	if db.Format == archive.OdooZip {
		z, err := archive.OpenOdooZip(db.Path)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrDatabase, err)
		}
		defer z.Close()
		r, err := z.DumpSQL()
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrDatabase, err)
		}
		defer r.Close()
		found, err := archive.Extensions(r)
		if err != nil {
			return nil, fmt.Errorf("%w: reading %s: %w", ErrDatabase, db.Path, err)
		}
		return found, nil
	}
	pr, pw := io.Pipe()
	var found []archive.Extension
	scanned := make(chan error, 1)
	go func() {
		var err error
		if found, err = archive.Extensions(pr); err == nil {
			// pg_restore must be able to write the rest.
			_, err = io.Copy(io.Discard, pr)
		}
		scanned <- err
	}()
	cmd := []string{"pg_restore", "--section=pre-data", "-f", "-"}
	stderr := &lastLines{max: 50}
	exit, err := b.pipeExec(ctx, pg, postgresSystemUser, cmd, copyFile(db.Path, nil), pw, stderr)
	pw.Close()
	serr := <-scanned
	switch {
	case err != nil:
		return nil, err
	case exit != 0:
		return nil, fmt.Errorf("%w: reading the archive failed (pg_restore exited %d): %s", ErrDatabase, exit, stderr.String())
	}
	return found, serr
}

// copyFile produces the content of a host file, counted by m when set.
func copyFile(path string, m *meter) func(io.Writer) error {
	return func(w io.Writer) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		if m != nil {
			info, err := f.Stat()
			if err != nil {
				return err
			}
			m.expect(info.Size())
			w = io.MultiWriter(w, m)
		}
		_, err = io.Copy(w, f)
		return err
	}
}

// loadDatabase streams the database part into tmp, in the postgres
// container, as the role made for this load, which has the same name.
// extensions are those of the backup; m counts what is read of it.
func (b boundEnvironment) loadDatabase(ctx context.Context, pg runtime.ContainerInfo, tmp string, db archive.Database,
	extensions []archive.Extension, m *meter) error {
	var cmd []string
	var produce func(io.Writer) error
	switch db.Format {
	case archive.OdooZip:
		key, err := archive.RestrictKey()
		if err != nil {
			return err
		}
		cmd = []string{"psql", "-X", "-q", "-U", tmp, "-v", "ON_ERROR_STOP=1", "-d", connectTo(tmp), "-f", "-"}
		produce = func(w io.Writer) error {
			z, err := archive.OpenOdooZip(db.Path)
			if err != nil {
				return err
			}
			defer z.Close()
			r, err := z.DumpSQL()
			if err != nil {
				return err
			}
			defer r.Close()
			// psql runs it first, so the file cannot run meta-commands.
			if _, err := io.WriteString(w, "\\restrict "+key+"\n"); err != nil {
				return err
			}
			m.expect(z.DumpSize())
			return archive.FilterDump(w, io.TeeReader(r, m))
		}
	case archive.PgCustom:
		cmd = []string{"pg_restore", "-U", tmp, "--no-owner", "--no-acl", "--exit-on-error"}
		if b.cfg.Postgres < 13 || hasVector(extensions) {
			// Only an extension's owner comments on it: the superuser, for all
			// of them on 12 and for vector everywhere. The comments of the
			// tables are lost too; keeping them would need an edited list of
			// the archive's content (ADR 0016 §4).
			cmd = append(cmd, "--no-comments")
		}
		cmd = append(cmd, "-d", connectTo(tmp))
		produce = copyFile(db.Path, m)
	default:
		return fmt.Errorf("%w: format %s", ErrDatabase, db.Format)
	}
	stderr := &lastLines{max: 50}
	exit, err := b.pipeExec(ctx, pg, postgresSystemUser, cmd, produce, nil, stderr)
	if err != nil {
		return err
	}
	if exit != 0 {
		return fmt.Errorf("%w: loading the database failed (%s exited %d): %s", ErrDatabase, cmd[0], exit, stderr.String())
	}
	return nil
}

// hasFilestore reports whether the backup comes with a filestore part.
func (p restorePlan) hasFilestore() bool {
	return p.db.Format == archive.OdooZip || p.filestore != ""
}

// loadFilestore streams the filestore part into tmp's filestore; m counts
// the content of its files.
func (b boundEnvironment) loadFilestore(ctx context.Context, odoo runtime.ContainerInfo, tmp string,
	req RestoreDatabaseRequest, plan restorePlan, m *meter) (int, error) {
	files := 0
	produce := func(w io.Writer) error {
		var err error
		files, err = archive.WriteFilestoreTar(w, plan.filestore, req.Filestore, m.expect, m)
		return err
	}
	if plan.db.Format == archive.OdooZip {
		produce = func(w io.Writer) error {
			z, err := archive.OpenOdooZip(plan.db.Path)
			if err != nil {
				return err
			}
			defer z.Close()
			files, err = archive.WriteOdooZipFilestoreTar(w, z.Filestore(), m.expect, m)
			return err
		}
	}
	stderr := &lastLines{max: 50}
	exit, err := b.pipeExec(ctx, odoo, "", []string{"sh", "-c", filestoreExtractScript, "sh", filestorePath(tmp)}, produce, nil, stderr)
	if err != nil {
		return files, err
	}
	if exit != 0 {
		return files, fmt.Errorf("%w: extracting the filestore failed (tar exited %d): %s", ErrDatabase, exit, stderr.String())
	}
	return files, nil
}

// errCommandEnded unblocks a producer whose command stopped reading.
var errCommandEnded = errors.New("the command stopped reading its input")

// pipeExec runs cmd in container c with stdin fed by produce. An error of
// produce, such as an unsafe filestore entry, wins over the exit code it
// causes.
func (b boundEnvironment) pipeExec(ctx context.Context, c runtime.ContainerInfo, user string, cmd []string,
	produce func(io.Writer) error, stdout, stderr io.Writer) (int, error) {
	pr, pw := io.Pipe()
	produced := make(chan error, 1)
	go func() {
		err := produce(pw)
		pw.CloseWithError(err)
		produced <- err
	}()
	exit, err := b.runRemote(ctx, c, runtime.ExecRequest{Cmd: cmd, User: user, Stdin: pr, Stdout: stdout, Stderr: stderr})
	pr.CloseWithError(errCommandEnded)
	perr := <-produced
	if err != nil {
		return 0, err
	}
	if perr != nil && !errors.Is(perr, errCommandEnded) {
		return 0, fmt.Errorf("%w: %w", ErrDatabase, perr)
	}
	return exit, nil
}

// moveFilestore renames tmp's filestore to name's.
func (b boundEnvironment) moveFilestore(ctx context.Context, odoo runtime.ContainerInfo, tmp, name string) error {
	var errOut strings.Builder
	result, err := b.containers.ExecContainer(ctx, odoo.ID, runtime.ExecRequest{
		Cmd: []string{"mv", "-T", "--", filestorePath(tmp), filestorePath(name)}, Stderr: &errOut})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("%w: moving the filestore exited %d: %s", ErrDatabase, result.ExitCode, strings.TrimSpace(errOut.String()))
	}
	return nil
}
