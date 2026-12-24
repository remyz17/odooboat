package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

func (f *lifecycleFixture) create(ctx context.Context, name string, opts DatasetCreateOptions, r Reporter) (CreateDatabaseResult, error) {
	return f.service.CreateDatabase(ctx, CreateDatabaseRequest{
		Selector: f.selector, Name: name, Options: opts, Wait: WaitOptions{Policy: WaitFailFast}, Reporter: r})
}

// commands lists, in order, what the fake answered: psql scripts by their
// first line, the helper, and record writes.
func (p *pgFake) order() []string {
	var out []string
	for _, c := range p.calls {
		first, _, _ := strings.Cut(c.script, "\n")
		out = append(out, first)
	}
	return out
}

func TestCreateDatabase(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()

	t.Run("creates hidden, then publishes", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		result, err := f.create(context.Background(), "demo", DatasetCreateOptions{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(fake.createRequests) != 1 {
			t.Fatalf("helper calls = %d", len(fake.createRequests))
		}
		req := fake.createRequests[0]
		want := map[string]any{"name": "demo", "modules": []any{"base"}, "demo": false, "language": "en_US",
			"country": nil, "login": "admin", "password": "admin", "odoo_args": []any{}}
		if fmt.Sprint(req) != fmt.Sprint(want) {
			t.Errorf("helper request = %v, want %v", req, want)
		}
		if got := fake.dbs["demo"].owner; got != envspec.PostgresUser {
			t.Errorf("owner = %q, want published to %q", got, envspec.PostgresUser)
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(fake.recordContent["demo"]), &record); err != nil {
			t.Fatalf("record %q: %v", fake.recordContent["demo"], err)
		}
		origin, _ := record["origin"].(map[string]any)
		if record["schema"] != float64(1) || origin["kind"] != "created" || record["series"] != "18.0" ||
			record["neutralized"] != nil || record["odooboat"] == "" || origin["time"] == nil {
			t.Errorf("record = %v", record)
		}
		if _, ok := record["neutralized"]; !ok {
			t.Error("record has no neutralized key")
		}
		if result.Series != "18.0" || result.Name != "demo" || !slices.Equal(result.Modules, []string{"base"}) || result.Login != "admin" {
			t.Errorf("result = %+v", result)
		}
	})

	t.Run("existing name is a conflict", func(t *testing.T) {
		for state, db := range map[string]*fakeDatabase{
			"ready":     odooDatabase("18.0.1.3"),
			"preparing": {owner: envspec.StagingRole, allowConnections: true},
			"closed":    {owner: envspec.PostgresUser},
		} {
			fake := f.databases(map[string]*fakeDatabase{"demo": db})
			_, err := f.create(context.Background(), "demo", DatasetCreateOptions{}, nil)
			if !errors.Is(err, ErrConflict) || Hint(err) != "odooboat db list" {
				t.Errorf("%s: err = %v (hint %q), want ErrConflict", state, err, Hint(err))
			}
			if state != "ready" && !strings.Contains(err.Error(), state) {
				t.Errorf("%s: message %q does not say so", state, err)
			}
			if len(fake.createRequests) != 0 {
				t.Errorf("%s: helper called", state)
			}
		}
	})

	t.Run("stale leftovers are removed first", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.filestores["demo"], fake.records["demo"] = true, true
		fake.recordContent["demo"] = `{"stale": true}`
		var seen []string
		f.engine.sessionOutput = func(req runtime.ExecRequest) (string, string, int) {
			seen = append(seen, fmt.Sprintf("filestore=%v record=%v", fake.filestores["demo"], fake.records["demo"]))
			return fake.session(req)
		}
		if _, err := f.create(context.Background(), "demo", DatasetCreateOptions{}, nil); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(seen, []string{"filestore=false record=false"}) {
			t.Errorf("at helper start: %v", seen)
		}
		if strings.Contains(fake.recordContent["demo"], "stale") {
			t.Error("stale record kept")
		}
	})

	t.Run("helper problems clean up", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.createProblems = []string{"company country is none, expected ZZ"}
		_, err := f.create(context.Background(), "demo", DatasetCreateOptions{Country: "ZZ"}, nil)
		if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "company country is none, expected ZZ") ||
			!strings.Contains(err.Error(), "the partial database was removed") {
			t.Fatalf("err = %v", err)
		}
		// Odoo's log, on the helper's stderr, explains the problems.
		if !strings.Contains(err.Error(), "odoo: CREATE DATABASE failed") {
			t.Errorf("err = %v, want Odoo's log", err)
		}
		if fake.dbs["demo"] != nil || fake.filestores["demo"] || fake.records["demo"] {
			t.Errorf("left: db %v filestore %v record %v", fake.dbs["demo"], fake.filestores["demo"], fake.records["demo"])
		}
	})

	t.Run("helper crash cleans up", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.createCrash = true
		_, err := f.create(context.Background(), "demo", DatasetCreateOptions{}, nil)
		if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "helper exited 2 without a report") ||
			!strings.Contains(err.Error(), "ImportError: boom") {
			t.Fatalf("err = %v", err)
		}
		if fake.dbs["demo"] != nil || fake.filestores["demo"] || fake.records["demo"] {
			t.Error("crash left data behind")
		}
	})

	t.Run("cleanup failure is partial", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.createProblems = []string{"base is to install, expected installed"}
		fake.failOn = "DROP DATABASE"
		_, err := f.create(context.Background(), "demo", DatasetCreateOptions{}, nil)
		if !errors.Is(err, ErrDatabase) || !strings.Contains(Hint(err), "odooboat db drop demo") {
			t.Fatalf("err = %v (hint %q)", err, Hint(err))
		}
	})

	t.Run("invalid name or option", func(t *testing.T) {
		for _, c := range []struct {
			name string
			opts DatasetCreateOptions
		}{
			{"ob-test-x", DatasetCreateOptions{}}, {"-x", DatasetCreateOptions{}},
			{"demo", DatasetCreateOptions{Modules: []string{"Sale"}}}, {"demo", DatasetCreateOptions{Country: "BEL"}},
		} {
			fake := f.databases(map[string]*fakeDatabase{})
			if _, err := f.create(context.Background(), c.name, c.opts, nil); !errors.Is(err, ErrDatabase) {
				t.Errorf("%s %+v: err = %v, want ErrDatabase", c.name, c.opts, err)
			}
			if len(fake.calls) != 0 || len(fake.createRequests) != 0 {
				t.Errorf("%s %+v: commands ran", c.name, c.opts)
			}
		}
	})
}

func TestCreateDatabaseNotRunning(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	if _, err := f.create(context.Background(), "demo", DatasetCreateOptions{}, nil); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("err = %v, want ErrNotRunning", err)
	}
}

func TestCreateDatabaseInterrupted(t *testing.T) {
	shortGrace(t)
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{})
	fake.helperStarted = make(chan struct{})
	session := newFakeSession(map[runtime.Signal]int{runtime.SignalTerm: 143})
	f.engine.nextSession = session

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := f.create(ctx, "demo", DatasetCreateOptions{}, nil)
		done <- err
	}()
	<-fake.helperStarted
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) || Hint(err) != "run odooboat db drop demo to remove it" {
		t.Fatalf("err = %v (hint %q)", err, Hint(err))
	}
	if signals, _, _ := session.recorded(); !slices.Contains(signals, runtime.SignalTerm) {
		t.Errorf("signals = %v, want SIGTERM", signals)
	}
	for _, s := range fake.order() {
		if strings.Contains(s, "DROP DATABASE") || strings.Contains(s, "ALLOW_CONNECTIONS") {
			t.Error("an interrupted creation was cleaned up")
		}
	}
	if d := fake.dbs["demo"]; d == nil || d.owner != envspec.StagingRole {
		t.Errorf("demo = %+v, want left owned by %s", d, envspec.StagingRole)
	}
}

func TestCreateDatabasePasswordStaysOnStdin(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{})
	events := &recorder{}
	result, err := f.create(context.Background(), "demo", DatasetCreateOptions{Password: "hunter2"}, events)
	if err != nil {
		t.Fatal(err)
	}
	if fake.createRequests[0]["password"] != "hunter2" {
		t.Fatal("password did not reach the helper")
	}
	for _, c := range append(slices.Clone(f.engine.execCalls), f.engine.sessionCalls...) {
		if strings.Contains(strings.Join(c.req.Cmd, " "), "hunter2") {
			t.Errorf("command carries the password: %q", c.req.Cmd)
		}
	}
	if out, _ := json.Marshal(result); strings.Contains(string(out), "hunter2") {
		t.Errorf("result carries the password: %s", out)
	}
	for _, e := range events.all() {
		if strings.Contains(fmt.Sprintf("%+v", e), "hunter2") {
			t.Errorf("event carries the password: %+v", e)
		}
	}
	if strings.Contains(fake.recordContent["demo"], "hunter2") {
		t.Error("record carries the password")
	}
}

const createConfig = "  database:\n    name: demo\n    create:\n      modules: [sale]\n"

func TestUpCreatesConfiguredDatabase(t *testing.T) {
	t.Run("creates once, then keeps", func(t *testing.T) {
		f := newLifecycle(t, newResourceEngine(t), createConfig)
		fake := f.databases(map[string]*fakeDatabase{})
		first := f.mustUp()
		if len(fake.createRequests) != 1 || fmt.Sprint(fake.createRequests[0]["modules"]) != "[base sale]" {
			t.Fatalf("helper requests = %v", fake.createRequests)
		}
		if first.Database == nil || *first.Database != (UpDatabase{Name: "demo", Action: ActionCreated, Series: "18.0"}) {
			t.Fatalf("database = %+v", first.Database)
		}
		f.rewrite("  database:\n    name: demo\n    create:\n      modules: [crm]\n")
		second := f.mustUp()
		if len(fake.createRequests) != 1 {
			t.Fatalf("second up called the helper again: %v", fake.createRequests)
		}
		if second.Database == nil || second.Database.Action != ActionKept {
			t.Fatalf("second database = %+v", second.Database)
		}
	})

	t.Run("in preparation is a conflict", func(t *testing.T) {
		f := newLifecycle(t, newResourceEngine(t), createConfig)
		fake := f.databases(map[string]*fakeDatabase{"demo": {owner: envspec.StagingRole, allowConnections: true}})
		result, err := f.up(false)
		if !errors.Is(err, ErrConflict) || Hint(err) != "odooboat db drop demo" || !strings.Contains(err.Error(), "in preparation") {
			t.Fatalf("err = %v (hint %q)", err, Hint(err))
		}
		if result.URL == "" {
			t.Error("the environment URL is lost")
		}
		if len(fake.createRequests) != 0 {
			t.Error("helper called")
		}
	})

	t.Run("closed is a conflict", func(t *testing.T) {
		f := newLifecycle(t, newResourceEngine(t), createConfig)
		f.databases(map[string]*fakeDatabase{"demo": {owner: envspec.PostgresUser}})
		if _, err := f.up(false); !errors.Is(err, ErrConflict) || Hint(err) != "odooboat db drop demo" {
			t.Fatalf("err = %v (hint %q)", err, Hint(err))
		}
	})

	t.Run("without create, up reads no database", func(t *testing.T) {
		f := newLifecycle(t, newResourceEngine(t), "  database:\n    name: demo\n")
		fake := f.databases(map[string]*fakeDatabase{})
		if result := f.mustUp(); result.Database != nil {
			t.Errorf("database = %+v", result.Database)
		}
		if slices.ContainsFunc(fake.calls, func(c sqlCall) bool { return c.script == listDatabasesScript }) {
			t.Errorf("psql calls = %v", fake.order())
		}
	})

	t.Run("unset password variable fails before anything", func(t *testing.T) {
		engine := newResourceEngine(t)
		f := newLifecycle(t, engine, "  database:\n    name: demo\n    create:\n      password: {env: OB_TEST_PW_UNSET}\n")
		if _, err := f.up(false); err == nil || !strings.Contains(err.Error(), "database.create.password") {
			t.Fatalf("err = %v", err)
		}
		if len(engine.containers) != 0 {
			t.Error("containers were created")
		}
	})
}

// PostgreSQL's own databases exist in every cluster, and db list hides them.
func TestSystemDatabaseNames(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
	for _, name := range []string{"postgres", "template0", "template1"} {
		_, createErr := f.create(context.Background(), name, DatasetCreateOptions{}, nil)
		_, cloneErr := f.clone(context.Background(), "demo", name, false)
		_, restoreErr := f.restore(context.Background(), RestoreDatabaseRequest{Name: name, File: customDump(t, 15)})
		for command, err := range map[string]error{"create": createErr, "clone": cloneErr, "restore": restoreErr} {
			if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), `"`+name+`" is a database of PostgreSQL itself`) {
				t.Errorf("%s %s: err = %v", command, name, err)
			}
		}
	}
	if len(fake.calls) != 0 {
		t.Errorf("calls %q", fake.order())
	}
}
