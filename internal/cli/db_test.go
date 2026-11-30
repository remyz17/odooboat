package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/remyz17/odooboat/internal/app"
)

// fakeDatasets answers dataset operations with fixed results.
type fakeDatasets struct {
	list    app.DatabaseListResult
	listErr error
	lists   []app.DatabaseListRequest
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
		{Name: "demo", Series: "18.0", State: app.DatasetReady, Default: true},
		{Name: "import", State: app.DatasetPreparing},
	}}

	r := runDatasets(t, &fakeDatasets{list: listed}, nil, "", "db", "list")
	if r.code != 0 {
		t.Fatalf("db list: exit %d, stderr %q", r.code, r.stderr)
	}
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	fields := func(i int) []string { return strings.Fields(lines[i]) }
	if len(lines) != 4 || strings.Join(fields(1), " ") != "NAME SERIES STATE DEFAULT" ||
		strings.Join(fields(2), " ") != "demo 18.0 ready *" || strings.Join(fields(3), " ") != "import — in preparation" {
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
	if r.code != 0 || !strings.Contains(r.stdout, "no databases yet; create one with the database manager at http://127.0.0.1:5555/web/database/manager") {
		t.Fatalf("empty db list: exit %d, %q", r.code, r.stdout)
	}

	r = runDatasets(t, &fakeDatasets{listErr: fmt.Errorf("%w: never started", app.ErrNotRunning)}, nil, "", "db", "list")
	if r.code != ExitNotRunning {
		t.Fatalf("not running: exit %d, want %d", r.code, ExitNotRunning)
	}
}
