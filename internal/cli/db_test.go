package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/remyz17/odooboat/internal/app"
)

// fakeDatasets answers dataset operations with fixed results.
type fakeDatasets struct {
	list       app.DatabaseListResult
	listErr    error
	lists      []app.DatabaseListRequest
	drops      []app.DropDatabaseRequest
	dropped    []string
	creates    []app.CreateDatabaseRequest
	createErr  error
	clones     []app.CloneDatabaseRequest
	cloneErr   error
	exports    []app.ExportDatabaseRequest
	exportErr  error
	restores   []app.RestoreDatabaseRequest
	restoreErr error
	confirmed  []bool
}

func (f *fakeDatasets) ExportDatabase(_ context.Context, req app.ExportDatabaseRequest) (app.ExportDatabaseResult, error) {
	f.exports = append(f.exports, req)
	return app.ExportDatabaseResult{Environment: "default", Name: req.Name, File: req.File, Series: "18.0", Size: 12_300_000, Files: 42}, f.exportErr
}

// RestoreDatabase asks for confirmation when replacing, as the app does
// for an existing name.
func (f *fakeDatasets) RestoreDatabase(ctx context.Context, req app.RestoreDatabaseRequest) (app.RestoreDatabaseResult, error) {
	f.restores = append(f.restores, req)
	result := app.RestoreDatabaseResult{Environment: "default", Name: req.Name, Series: "18.0", URL: "http://127.0.0.1:5555", Source: "backup.zip",
		Formats: []string{"odoo-zip"}, Filestore: true, Neutralized: !req.NoNeutralize, Identity: "new", Replaced: req.Replace}
	if req.Replace {
		ok := false
		var err error
		if req.Confirm != nil {
			ok, err = req.Confirm(ctx, "Replace database?")
		}
		f.confirmed = append(f.confirmed, ok)
		if err != nil {
			return result, err
		}
		if !ok {
			return result, fmt.Errorf("%w: not replaced", app.ErrNotConfirmed)
		}
	}
	return result, f.restoreErr
}

func (f *fakeDatasets) CloneDatabase(_ context.Context, req app.CloneDatabaseRequest) (app.CloneDatabaseResult, error) {
	f.clones = append(f.clones, req)
	return app.CloneDatabaseResult{Environment: "default", Source: req.Source, Target: req.Target, Series: "18.0",
		URL: "http://127.0.0.1:5555", Neutralized: req.Neutralize}, f.cloneErr
}

func (f *fakeDatasets) CreateDatabase(_ context.Context, req app.CreateDatabaseRequest) (app.CreateDatabaseResult, error) {
	f.creates = append(f.creates, req)
	modules := append([]string{"base"}, req.Options.Modules...)
	return app.CreateDatabaseResult{Environment: "default", Name: req.Name, Series: "18.0", URL: "http://127.0.0.1:5555",
		Modules: modules, Demo: req.Options.Demo, Language: "en_US", Country: req.Options.Country, Login: "admin"}, f.createErr
}

func (f *fakeDatasets) ListDatabases(_ context.Context, req app.DatabaseListRequest) (app.DatabaseListResult, error) {
	f.lists = append(f.lists, req)
	return f.list, f.listErr
}

func runDatasets(t *testing.T, datasets DatasetService, terminal Terminal, stdin string, args ...string) accessRun {
	t.Helper()
	var stdout, stderr bytes.Buffer
	deps := Dependencies{Stdin: strings.NewReader(stdin), Stdout: &stdout, Stderr: &stderr, WorkingDir: t.TempDir(),
		Datasets: datasets, Terminal: terminal}
	code := runRoot(context.Background(), NewRootCommand(deps), args, deps)
	return accessRun{code, stdout.String(), stderr.String()}
}

func TestDBListCommand(t *testing.T) {
	listed := app.DatabaseListResult{Environment: "default", URL: "http://127.0.0.1:5555", Databases: []app.DatasetInfo{
		{Name: "demo", Series: "18.0", State: app.DatasetReady, Default: true, Origin: &app.DatasetOrigin{Kind: "created"}},
		{Name: "import", State: app.DatasetPreparing},
	}}

	r := runDatasets(t, &fakeDatasets{list: listed}, nil, "", "db", "list")
	if r.code != 0 {
		t.Fatalf("db list: exit %d, stderr %q", r.code, r.stderr)
	}
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	fields := func(i int) []string { return strings.Fields(lines[i]) }
	if len(lines) != 4 || strings.Join(fields(1), " ") != "NAME SERIES STATE FROM DEFAULT" ||
		strings.Join(fields(2), " ") != "demo 18.0 ready created *" || strings.Join(fields(3), " ") != "import — in preparation —" {
		t.Fatalf("db list text:\n%s", r.stdout)
	}

	r = runDatasets(t, &fakeDatasets{list: listed}, nil, "", "--output", "json", "db", "list")
	var decoded struct {
		Databases []map[string]any `json:"databases"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &decoded) != nil || len(decoded.Databases) != 2 {
		t.Fatalf("db list json: exit %d, %q", r.code, r.stdout)
	}
	if d := decoded.Databases[1]; d["name"] != "import" || d["state"] != "preparing" || d["default"] != false {
		t.Fatalf("json row = %v", d)
	}

	empty := app.DatabaseListResult{Environment: "default", URL: "http://127.0.0.1:5555", Databases: []app.DatasetInfo{}}
	r = runDatasets(t, &fakeDatasets{list: empty}, nil, "", "db", "list")
	if r.code != 0 || !strings.Contains(r.stdout, "no databases yet; create one with odooboat db create NAME") {
		t.Fatalf("empty db list: exit %d, %q", r.code, r.stdout)
	}

	r = runDatasets(t, &fakeDatasets{listErr: fmt.Errorf("%w: never started", app.ErrNotRunning)}, nil, "", "db", "list")
	if r.code != ExitNotRunning {
		t.Fatalf("not running: exit %d, want %d", r.code, ExitNotRunning)
	}
}

// promptTerminal reports which of stdin and stderr are terminals.
type promptTerminal struct {
	noTerminal
	stdin, stderr bool
}

func (t promptTerminal) StdinIsTerminal() bool  { return t.stdin }
func (t promptTerminal) StderrIsTerminal() bool { return t.stderr }

// blockingReader never returns, like a terminal nobody answers.
type blockingReader struct{}

func (blockingReader) Read([]byte) (int, error) { select {} }

func TestConfirmer(t *testing.T) {
	ask := func(t *testing.T, terminal Terminal, stdin io.Reader, yes bool) (bool, error, string) {
		t.Helper()
		var stderr bytes.Buffer
		deps := Dependencies{Stdin: stdin, Stderr: &stderr, Terminal: terminal}
		ok, err := confirmer(deps, &globalFlags{}, yes, "drop")(context.Background(), `Drop database "demo" and its filestore?`)
		return ok, err, stderr.String()
	}
	both := promptTerminal{stdin: true, stderr: true}

	if ok, err, written := ask(t, nil, strings.NewReader("n\n"), true); !ok || err != nil || written != "" {
		t.Fatalf("--yes = %v, %v, wrote %q", ok, err, written)
	}
	for _, terminal := range []Terminal{nil, promptTerminal{stdin: true}, promptTerminal{stderr: true}} {
		stdin := strings.NewReader("y\n")
		ok, err, written := ask(t, terminal, stdin, false)
		if ok || !errors.Is(err, app.ErrNotConfirmed) || !strings.Contains(app.Hint(err), "--yes") || written != "" || stdin.Len() != 2 {
			t.Fatalf("%T without a terminal = %v, %v (hint %q), wrote %q", terminal, ok, err, app.Hint(err), written)
		}
	}
	for answer, want := range map[string]bool{"y\n": true, "YES\n": true, " yes \n": true, "n\n": false, "\n": false, "maybe\n": false, "": false} {
		ok, err, written := ask(t, both, strings.NewReader(answer), false)
		if err != nil || ok != want {
			t.Errorf("answer %q = %v, %v, want %v", answer, ok, err, want)
		}
		if written != `Drop database "demo" and its filestore? [y/N] ` {
			t.Errorf("question written = %q", written)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := confirmer(Dependencies{Stdin: blockingReader{}, Stderr: io.Discard, Terminal: both}, &globalFlags{}, false, "drop")(ctx, "Drop?")
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted prompt = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an interrupted prompt kept waiting for an answer")
	}
}

func (f *fakeDatasets) DropDatabase(ctx context.Context, req app.DropDatabaseRequest) (app.DropDatabaseResult, error) {
	f.drops = append(f.drops, req)
	result := app.DropDatabaseResult{Environment: "default", Name: req.Name, Removed: []app.ResourceKind{}}
	ok := false
	var err error
	if req.Confirm != nil {
		ok, err = req.Confirm(ctx, fmt.Sprintf("Drop database %q and its filestore?", req.Name))
	}
	if err != nil {
		return result, err
	}
	if !ok {
		return result, fmt.Errorf("%w: database %q was not dropped", app.ErrNotConfirmed, req.Name)
	}
	f.dropped = append(f.dropped, req.Name)
	result.Removed = []app.ResourceKind{app.ResourceDatabase, app.ResourceFilestore, app.ResourceDatasetRecord}
	return result, nil
}

func TestDBDropCommand(t *testing.T) {
	fake := &fakeDatasets{}
	r := runDatasets(t, fake, nil, "", "db", "drop", "demo")
	if r.code != ExitError || !strings.Contains(r.stderr, "--yes") || len(fake.dropped) != 0 {
		t.Fatalf("without a terminal: exit %d, stderr %q, dropped %v", r.code, r.stderr, fake.dropped)
	}

	r = runDatasets(t, fake, nil, "", "db", "drop", "demo", "--yes")
	if r.code != 0 || !strings.Contains(r.stdout, "demo") || !strings.Contains(r.stdout, "filestore") ||
		!strings.Contains(r.stdout, "dataset-record") || len(fake.dropped) != 1 {
		t.Fatalf("--yes: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if req := fake.drops[len(fake.drops)-1]; req.Wait != lockWait || req.Reporter == nil {
		t.Fatalf("request = %+v, want the lock wait and a reporter", req)
	}

	r = runDatasets(t, fake, nil, "", "--output", "json", "db", "drop", "demo", "--yes")
	var decoded struct {
		Environment string   `json:"environment"`
		Name        string   `json:"name"`
		Removed     []string `json:"removed"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &decoded) != nil || decoded.Name != "demo" ||
		strings.Join(decoded.Removed, ",") != "database,filestore,dataset-record" {
		t.Fatalf("json: exit %d, %q", r.code, r.stdout)
	}

	r = runDatasets(t, fake, nil, "", "db", "drop")
	if r.code != ExitUsage {
		t.Fatalf("without a name: exit %d", r.code)
	}
}

func TestDBCreateCommand(t *testing.T) {
	fake := &fakeDatasets{}
	r := runDatasets(t, fake, nil, "", "db", "create", "demo", "-i", "sale, stock", "-i", " crm", "--demo", "--country", "BE",
		"--password", "hunter2", "--", "--log-level=debug")
	if r.code != 0 || len(fake.creates) != 1 {
		t.Fatalf("db create: exit %d, stderr %q", r.code, r.stderr)
	}
	req := fake.creates[0]
	if req.Name != "demo" || strings.Join(req.Options.Modules, " ") != "sale stock crm" || !req.Options.Demo ||
		req.Options.Country != "BE" || req.Options.Password != "hunter2" || strings.Join(req.OdooArgs, " ") != "--log-level=debug" {
		t.Fatalf("request = %+v", req)
	}
	want := []string{"demo + created", "series 18.0", "modules base, sale, stock, crm", "demo on", "language en_US",
		"country BE", "login admin", "open http://127.0.0.1:5555"}
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	var got []string
	for _, l := range lines {
		got = append(got, strings.Join(strings.Fields(l), " "))
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("text:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout+r.stderr, "hunter2") {
		t.Fatal("output shows the password")
	}

	r = runDatasets(t, &fakeDatasets{}, nil, "", "--output", "json", "db", "create", "demo", "--password", "hunter2")
	if r.code != 0 || strings.Contains(r.stdout, "password") || strings.Contains(r.stdout, "hunter2") {
		t.Fatalf("json: exit %d, %q", r.code, r.stdout)
	}
	var decoded map[string]any
	if json.Unmarshal([]byte(r.stdout), &decoded) != nil || decoded["name"] != "demo" || decoded["series"] != "18.0" {
		t.Fatalf("json = %q", r.stdout)
	}

	for _, args := range [][]string{{"db", "create"}, {"db", "create", "a", "b"}} {
		if r := runDatasets(t, &fakeDatasets{}, nil, "", args...); r.code != ExitUsage {
			t.Errorf("%v: exit %d, want %d", args, r.code, ExitUsage)
		}
	}
	for err, code := range map[error]int{
		fmt.Errorf("%w: database \"demo\" already exists", app.ErrConflict): ExitConflict,
		fmt.Errorf("%w: creation failed", app.ErrDatabase):                  ExitError,
	} {
		if r := runDatasets(t, &fakeDatasets{createErr: err}, nil, "", "db", "create", "demo"); r.code != code {
			t.Errorf("%v: exit %d, want %d", err, r.code, code)
		}
	}
}

func TestDBListWarnings(t *testing.T) {
	listed := app.DatabaseListResult{Environment: "default", Databases: []app.DatasetInfo{{Name: "demo", Series: "18.0", State: app.DatasetReady}},
		Warnings: []string{"dataset records could not be read; provenance is unknown"}}
	r := runDatasets(t, &fakeDatasets{list: listed}, nil, "", "db", "list")
	if r.code != 0 || !strings.Contains(r.stdout+r.stderr, "dataset records could not be read; provenance is unknown") {
		t.Fatalf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	listed.Databases = nil
	r = runDatasets(t, &fakeDatasets{list: listed}, nil, "", "db", "list")
	if r.code != 0 || !strings.Contains(r.stdout, "no databases yet") || !strings.Contains(r.stdout+r.stderr, "provenance is unknown") {
		t.Fatalf("without databases: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
}

func TestDBCloneCommand(t *testing.T) {
	fake := &fakeDatasets{}
	r := runDatasets(t, fake, nil, "", "db", "clone", "demo", "copy", "--neutralize")
	if r.code != 0 || len(fake.clones) != 1 {
		t.Fatalf("db clone: exit %d, stderr %q", r.code, r.stderr)
	}
	if req := fake.clones[0]; req.Source != "demo" || req.Target != "copy" || !req.Neutralize {
		t.Fatalf("request = %+v", req)
	}
	var got []string
	for _, l := range strings.Split(strings.TrimRight(r.stdout, "\n"), "\n") {
		got = append(got, strings.Join(strings.Fields(l), " "))
	}
	want := []string{"copy + cloned", "from demo", "series 18.0", "neutralized yes", "open http://127.0.0.1:5555"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("text:\n%s", r.stdout)
	}

	r = runDatasets(t, &fakeDatasets{}, nil, "", "--output", "json", "db", "clone", "demo", "copy")
	var decoded map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &decoded) != nil || decoded["source"] != "demo" || decoded["target"] != "copy" {
		t.Fatalf("json: exit %d, %q", r.code, r.stdout)
	}
	for _, args := range [][]string{{"db", "clone", "demo"}, {"db", "clone", "a", "b", "c"}} {
		if r := runDatasets(t, &fakeDatasets{}, nil, "", args...); r.code != ExitUsage {
			t.Errorf("%v: exit %d", args, r.code)
		}
	}
	for err, code := range map[error]int{
		fmt.Errorf("%w: exists", app.ErrConflict):       ExitConflict,
		fmt.Errorf("%w: 17.0", app.ErrIncompatibleData): ExitConflict,
	} {
		if r := runDatasets(t, &fakeDatasets{cloneErr: err}, nil, "", "db", "clone", "demo", "copy"); r.code != code {
			t.Errorf("%v: exit %d, want %d", err, r.code, code)
		}
	}
}

// A second interrupt must not exit before the clone reopens its source.
func TestDBCloneHoldsSecondInterrupt(t *testing.T) {
	for name, fake := range map[string]*fakeDatasets{"success": {}, "failure": {cloneErr: app.ErrDatabase}} {
		interrupts := &fakeInterrupts{}
		deps := Dependencies{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, WorkingDir: t.TempDir(),
			Datasets: fake, Interrupts: interrupts}
		runRoot(context.Background(), NewRootCommand(deps), []string{"db", "clone", "demo", "copy"}, deps)
		if interrupts.held != 1 || interrupts.released != 1 {
			t.Errorf("%s: held %d, released %d", name, interrupts.held, interrupts.released)
		}
	}
}

func TestDBRestoreCommand(t *testing.T) {
	fake := &fakeDatasets{}
	r := runDatasets(t, fake, nil, "", "db", "restore", "prod", "backup.zip", "--filestore", "fs.tgz", "--no-neutralize", "--keep-identity")
	if r.code != 0 || len(fake.restores) != 1 {
		t.Fatalf("db restore: exit %d, stderr %q", r.code, r.stderr)
	}
	// Paths are resolved against the working directory.
	if req := fake.restores[0]; req.Name != "prod" || !filepath.IsAbs(req.File) || filepath.Base(req.File) != "backup.zip" ||
		!filepath.IsAbs(req.Filestore) || filepath.Base(req.Filestore) != "fs.tgz" ||
		!req.NoNeutralize || !req.KeepIdentity || req.Replace {
		t.Fatalf("request = %+v", req)
	}
	var got []string
	for _, l := range strings.Split(strings.TrimRight(r.stdout, "\n"), "\n") {
		got = append(got, strings.Join(strings.Fields(l), " "))
	}
	want := []string{"prod + restored", "from backup.zip (odoo-zip)", "series 18.0", "filestore yes", "neutralized no",
		"identity new", "replaced no", "open http://127.0.0.1:5555"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("text:\n%s", r.stdout)
	}

	r = runDatasets(t, &fakeDatasets{}, nil, "", "--output", "json", "db", "restore", "prod", "backup.zip")
	var decoded map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &decoded) != nil || decoded["formats"] == nil {
		t.Fatalf("json: exit %d, %q", r.code, r.stdout)
	}
	if r := runDatasets(t, &fakeDatasets{}, nil, "", "db", "restore", "prod"); r.code != ExitUsage {
		t.Errorf("one argument: exit %d", r.code)
	}

	noTTY := &fakeDatasets{}
	r = runDatasets(t, noTTY, nil, "", "db", "restore", "prod", "backup.zip", "--replace")
	if r.code != ExitError || !strings.Contains(r.stderr, "--yes") || len(noTTY.confirmed) != 1 || noTTY.confirmed[0] {
		t.Fatalf("--replace without a terminal: exit %d, stderr %q, confirmed %v", r.code, r.stderr, noTTY.confirmed)
	}
	withYes := &fakeDatasets{}
	if r := runDatasets(t, withYes, nil, "", "db", "restore", "prod", "backup.zip", "--replace", "--yes"); r.code != 0 ||
		len(withYes.confirmed) != 1 || !withYes.confirmed[0] {
		t.Fatalf("--replace --yes: exit %d, confirmed %v", r.code, withYes.confirmed)
	}
	for err, code := range map[error]int{
		fmt.Errorf("%w: exists", app.ErrConflict):       ExitConflict,
		fmt.Errorf("%w: 17.0", app.ErrIncompatibleData): ExitConflict,
	} {
		if r := runDatasets(t, &fakeDatasets{restoreErr: err}, nil, "", "db", "restore", "prod", "backup.zip"); r.code != code {
			t.Errorf("%v: exit %d, want %d", err, r.code, code)
		}
	}
}

func TestDBExportCommand(t *testing.T) {
	fake := &fakeDatasets{}
	r := runDatasets(t, fake, nil, "", "db", "export", "demo", "demo.zip", "--force")
	if r.code != 0 || len(fake.exports) != 1 {
		t.Fatalf("db export: exit %d, stderr %q", r.code, r.stderr)
	}
	if req := fake.exports[0]; req.Name != "demo" || !filepath.IsAbs(req.File) || filepath.Base(req.File) != "demo.zip" || !req.Force {
		t.Fatalf("request = %+v", req)
	}
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	var got []string
	for _, l := range lines {
		got = append(got, strings.Join(strings.Fields(l), " "))
	}
	if got[0] != "demo + exported" || !slices.Contains(got, "size 12 MB") || !slices.Contains(got, "files 42") ||
		!slices.Contains(got, "series 18.0") || !strings.HasPrefix(got[1], "file /") {
		t.Fatalf("text:\n%s", r.stdout)
	}
	r = runDatasets(t, &fakeDatasets{}, nil, "", "--output", "json", "db", "export", "demo", "demo.zip")
	var decoded map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &decoded) != nil || decoded["file"] == nil || decoded["size"] == nil {
		t.Fatalf("json: exit %d, %q", r.code, r.stdout)
	}
	if r := runDatasets(t, &fakeDatasets{}, nil, "", "db", "export", "demo"); r.code != ExitUsage {
		t.Errorf("one argument: exit %d", r.code)
	}
	if r := runDatasets(t, &fakeDatasets{exportErr: fmt.Errorf("%w: exists", app.ErrConflict)}, nil, "", "db", "export", "demo", "d.zip"); r.code != ExitConflict {
		t.Errorf("conflict: exit %d", r.code)
	}
}
