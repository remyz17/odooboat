package app

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// testFixture is a moduleFixture whose job answers test requests.
type testFixture struct {
	*moduleFixture
	// raw are the requests of the jobs; owner is who owned the dataset
	// when the last one ran.
	raw   []string
	owner string
}

func newTestFixture(t *testing.T, stdout string) *testFixture {
	f := &testFixture{moduleFixture: newModuleFixture(t)}
	f.engine.jobRun = func(_ runtime.ContainerSpec, files map[string][]byte) (string, string, int) {
		raw := files[envspec.RunDir+"/"+envspec.RequestFile]
		f.raw = append(f.raw, string(raw))
		var req struct {
			Database string `json:"database"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("request: %v", err)
		}
		if d := f.pg.dbs[req.Database]; d != nil {
			f.owner = d.owner
		}
		return stdout, "INFO loading\n", 0
	}
	f.engine.calls = nil
	return f
}

func (f *testFixture) test(ctx context.Context, req ModuleTestRequest) (ModuleTestResult, error) {
	req.Selector, req.Wait = f.selector, WaitOptions{Policy: WaitFailFast}
	return f.service.ModuleTest(ctx, req)
}

// throwaways are the ob-test- datasets of which any part is left.
func (f *testFixture) throwaways() []string {
	var out []string
	for name := range f.pg.dbs {
		if strings.HasPrefix(name, "ob-test-") {
			out = append(out, name)
		}
	}
	for name := range f.pg.filestores {
		if strings.HasPrefix(name, "ob-test-") && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func (f *testFixture) odooUntouched() {
	f.t.Helper()
	odoo := f.odooName()
	if slices.Contains(f.engine.calls, "stop "+odoo) || slices.Contains(f.engine.calls, "start "+odoo) {
		f.t.Errorf("odoo was stopped or started: %v", f.engine.calls)
	}
}

// testReport is a helper result as the test command prints it; edit changes
// a green run of one crm test.
func testReport(edit func(r map[string]any)) string {
	counts := func(run int) map[string]any {
		return map[string]any{"run": run, "passed": run, "failed": 0, "errors": 0, "skipped": 0, "duration": 0.5}
	}
	crm := counts(1)
	crm["name"], crm["requested"], crm["state"], crm["version"] = "crm", true, "installed", "18.0.1.0"
	r := map[string]any{"protocol": 1, "ok": true, "totals": counts(1), "modules": []any{crm}, "failures": []any{},
		"failures_truncated": 0, "skips": []any{}, "messages": []any{}, "messages_truncated": 0, "error": nil, "problems": []any{}}
	if edit != nil {
		edit(r)
	}
	out, _ := json.Marshal(r)
	return string(out) + "\n"
}

func oneFailure(r map[string]any) {
	r["ok"] = false
	r["totals"] = map[string]any{"run": 43, "passed": 40, "failed": 2, "errors": 1, "skipped": 0, "duration": 1.5}
	r["failures"] = []any{map[string]any{"test": "TestX.test_a", "module": "crm", "phase": "at_install", "kind": "failure",
		"file": "tests/test_x.py", "line": 57, "message": "AssertionError: 1 != 2", "traceback": "tb"}}
}

// noTests is a report where nothing ran for the named modules.
func noTests(names ...string) func(r map[string]any) {
	return func(r map[string]any) {
		modules := []any{}
		for _, n := range names {
			modules = append(modules, map[string]any{"name": n, "requested": true, "state": "installed", "version": "1.0"})
		}
		r["modules"], r["totals"] = modules, map[string]any{}
	}
}

func TestModuleTestThrowaway(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.raw) != 1 || !regexp.MustCompile(
		`^\{"protocol":1,"database":"ob-test-[0-9a-f]{8}","modules":\["crm"\],"update":\[\],"tags":""\}$`).MatchString(f.raw[0]) {
		t.Errorf("requests = %v", f.raw)
	}
	if f.owner != envspec.StagingRole {
		t.Errorf("owner during the job = %q, want hidden", f.owner)
	}
	f.odooUntouched()
	if left := f.throwaways(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	if !result.Throwaway || !result.Ran || !result.OK || result.Kept || result.URL != "" ||
		!strings.HasPrefix(result.Database, "ob-test-") || result.Totals.Passed != 1 || len(result.Warnings) != 0 {
		t.Errorf("result = %+v", result)
	}
	if len(result.Modules) != 1 || result.Modules[0].Run != 1 || result.Modules[0].Version != "18.0.1.0" {
		t.Errorf("modules = %+v", result.Modules)
	}
	asJSON, _ := json.Marshal(result)
	asYAML, _ := yaml.Marshal(result)
	if strings.Contains(string(asJSON), "null") || !strings.Contains(string(asJSON), `"version":"18.0.1.0","run":1,`) ||
		!strings.Contains(string(asYAML), "      run: 1\n") {
		t.Errorf("json = %s\nyaml = %s", asJSON, asYAML)
	}
}

func TestModuleTestFailures(t *testing.T) {
	f := newTestFixture(t, testReport(oneFailure))
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}})
	if !errors.Is(err, ErrTests) || !strings.Contains(err.Error(), "2 failed, 1 error of 43 tests") {
		t.Fatalf("err = %v", err)
	}
	want := TestFailure{Test: "TestX.test_a", Module: "crm", Phase: "at_install", Kind: "failure", File: "tests/test_x.py",
		Line: 57, Message: "AssertionError: 1 != 2", Traceback: "tb"}
	if len(result.Failures) != 1 || result.Failures[0] != want || result.OK || !result.Ran {
		t.Errorf("result = %+v", result)
	}
	if left := f.throwaways(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func TestModuleTestLoadError(t *testing.T) {
	f := newTestFixture(t, testReport(func(r map[string]any) {
		r["ok"], r["error"] = false, map[string]any{"type": "ParseError", "message": "bad view", "traceback": "tb"}
	}))
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}})
	if !errors.Is(err, ErrModule) || errors.Is(err, ErrTests) || !strings.Contains(err.Error(), "module test failed: ParseError: bad view") {
		t.Fatalf("err = %v", err)
	}
	if result.Error == nil || result.Error.Traceback != "tb" {
		t.Errorf("error = %+v", result.Error)
	}
}

func TestModuleTestVectorHint(t *testing.T) {
	for _, tc := range vectorErrors {
		f := newTestFixture(t, testReport(func(r map[string]any) {
			r["ok"], r["error"] = false, map[string]any{"type": tc.kind, "message": tc.message, "traceback": "tb"}
		}))
		_, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}})
		if !errors.Is(err, ErrModule) || !strings.HasSuffix(err.Error(), "module test failed: "+tc.kind+": "+tc.message) || Hint(err) != tc.hint {
			t.Errorf("err = %v (hint %q), want the hint %q", err, Hint(err), tc.hint)
		}
	}
}

func TestModuleTestProblems(t *testing.T) {
	f := newTestFixture(t, testReport(func(r map[string]any) {
		r["ok"], r["problems"] = false, []any{"a is wrong", "b too"}
	}))
	_, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}})
	if !errors.Is(err, ErrModule) || !strings.Contains(err.Error(), "a is wrong; b too") {
		t.Fatalf("err = %v", err)
	}
}

func TestModuleTestNoMatch(t *testing.T) {
	f := newTestFixture(t, testReport(noTests("crm")))
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}, Tags: "/crm:Nope"})
	if !errors.Is(err, ErrTests) || !strings.Contains(err.Error(), "no test matched /crm:Nope") || result.OK || len(result.Warnings) != 0 {
		t.Fatalf("err = %v, result = %+v", err, result)
	}
	result, err = f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}})
	if !errors.Is(err, ErrTests) || !strings.HasSuffix(err.Error(), ": no test ran") || result.OK ||
		!slices.Equal(result.Warnings, []string{"no test ran for module crm"}) {
		t.Fatalf("err = %v, result = %+v", err, result)
	}
}

func TestModuleTestOneModuleWithoutTests(t *testing.T) {
	f := newTestFixture(t, testReport(func(r map[string]any) {
		r["modules"] = append(r["modules"].([]any), map[string]any{"name": "sale", "requested": true, "state": "installed"})
	}))
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm", "sale"}})
	if err != nil || !slices.Equal(result.Warnings, []string{"no test ran for module sale"}) {
		t.Fatalf("err = %v, warnings = %q", err, result.Warnings)
	}
}

func TestModuleTestKeep(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}, Keep: true, Demo: true})
	if err != nil {
		t.Fatal(err)
	}
	if d := f.pg.dbs[result.Database]; d == nil || d.owner != envspec.PostgresUser {
		t.Errorf("%s = %+v", result.Database, d)
	}
	if !result.Kept || result.URL == "" || f.pg.createRequests[0]["demo"] != true {
		t.Errorf("result = %+v, create = %v", result, f.pg.createRequests)
	}
	f.odooUntouched()
	if slices.Contains(f.engine.calls, "sql reset") {
		t.Error("the states of a finished run were reset")
	}
}

func TestModuleTestKeepWithoutResult(t *testing.T) {
	f := newTestFixture(t, "Killed\n")
	var scripts []string
	f.pg.onScript = func(script string) { scripts = append(scripts, script) }
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}, Keep: true})
	if !errors.Is(err, ErrModule) || !strings.Contains(err.Error(), "no readable result (exit 0)") {
		t.Fatalf("err = %v", err)
	}
	reset, publish := slices.Index(scripts, resetModuleStatesScript), slices.Index(scripts, publishScript)
	if reset < 0 || publish < reset || !result.Kept || !result.Ran {
		t.Errorf("reset at %d, publish at %d, result = %+v", reset, publish, result)
	}
}

func TestModuleTestInterrupted(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	f.engine.jobBlock = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := f.engine.jobRun
	f.engine.jobRun = func(spec runtime.ContainerSpec, files map[string][]byte) (string, string, int) {
		time.AfterFunc(10*time.Millisecond, cancel)
		return run(spec, files)
	}
	_, err := f.test(ctx, ModuleTestRequest{Modules: []string{"crm"}, Keep: true})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	job := f.jobName()
	stop, remove := slices.Index(f.engine.calls, "stop "+job), slices.Index(f.engine.calls, "remove "+job)
	if job == "" || stop < 0 || remove < stop {
		t.Errorf("calls = %v", f.engine.calls)
	}
	if left := f.throwaways(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	f.odooUntouched()
}

func TestModuleTestInterruptedCreation(t *testing.T) {
	shortGrace(t)
	f := newTestFixture(t, testReport(nil))
	f.pg.helperStarted = make(chan struct{})
	f.engine.nextSession = newFakeSession(map[runtime.Signal]int{runtime.SignalTerm: 143})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-f.pg.helperStarted; cancel() }()
	_, err := f.test(ctx, ModuleTestRequest{Modules: []string{"crm"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if left := f.throwaways(); len(left) != 0 || f.jobName() != "" {
		t.Errorf("left: %v, calls = %v", left, f.engine.calls)
	}
}

func TestModuleTestDropFails(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	f.pg.failOn = "DROP DATABASE"
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}})
	if err == nil || Hint(err) != "run odooboat db drop "+result.Database {
		t.Fatalf("err = %v, hint %q", err, Hint(err))
	}

	f = newTestFixture(t, testReport(oneFailure))
	f.pg.failOn = "DROP DATABASE"
	result, err = f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}})
	if !errors.Is(err, ErrTests) {
		t.Fatalf("err = %v", err)
	}
	if len(result.Problems) != 1 || !strings.Contains(result.Problems[0], "odooboat db drop "+result.Database) {
		t.Errorf("problems = %q", result.Problems)
	}
}

func TestModuleTestExisting(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"sale"}, Database: "demo", Tags: "slow"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"protocol":1,"database":"demo","modules":["sale"],"update":["sale"],"tags":"slow"}`; !slices.Equal(f.raw, []string{want}) {
		t.Errorf("requests = %v", f.raw)
	}
	odoo, job := f.odooName(), f.jobName()
	want := []string{"stop " + odoo, "create " + job, "copy " + job, "start " + job, "remove " + job, "start " + odoo}
	if !slices.Equal(f.engine.calls, want) {
		t.Errorf("calls = %v", f.engine.calls)
	}
	if result.Throwaway || result.Kept || result.URL == "" || result.Database != "demo" ||
		!slices.Equal(result.Warnings, []string{`database "demo" was updated by the test run`}) {
		t.Errorf("result = %+v", result)
	}
}

func TestModuleTestExistingNoResult(t *testing.T) {
	f := newTestFixture(t, "")
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"sale"}, Database: "demo"})
	if !errors.Is(err, ErrModule) || !result.Ran {
		t.Fatalf("err = %v, result = %+v", err, result)
	}
	if len(result.Modules) != 1 || result.Modules[0].State != "installed" || result.Modules[0].Version != "18.0.1.0" {
		t.Errorf("modules = %+v, want the states read back", result.Modules)
	}
}

func TestModuleTestExistingNotInstalled(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	_, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}, Database: "demo"})
	if !errors.Is(err, ErrModuleRefused) || !strings.Contains(Hint(err), "odooboat module install crm") {
		t.Fatalf("err = %v, hint %q", err, Hint(err))
	}
	if len(f.engine.calls) != 0 {
		t.Errorf("calls = %v", f.engine.calls)
	}
}

func TestModuleTestKeptDataset(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	f.pg.dbs["ob-test-1"] = odooDatabase("18.0.1.3")
	if _, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"sale"}, Database: "ob-test-1"}); err != nil {
		t.Fatal(err)
	}
	if f.pg.dbs["ob-test-1"] == nil {
		t.Error("the kept dataset was dropped")
	}
	if _, err := f.run(context.Background(), ModuleActionUpdate, "ob-test-1", "sale"); !errors.Is(err, ErrDatabase) {
		t.Errorf("module update: err = %v", err)
	}
	if _, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"sale"}, Database: "ob-restore-1"}); !errors.Is(err, ErrDatabase) {
		t.Errorf("ob-restore-1: err = %v", err)
	}
}

func TestModuleTestLeftovers(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	f.pg.dbs["ob-test-dead"] = &fakeDatabase{owner: envspec.StagingRole, allowConnections: true, latestVersion: ptr("18.0.1.3")}
	if _, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"sale"}, Database: "demo"}); err != nil {
		t.Fatal(err)
	}
	if left := f.throwaways(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func TestModuleTestDrift(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	f.rewrite("    options:\n      limit_time_real: \"240\"\n")
	_, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}})
	if !errors.Is(err, ErrConflict) || !strings.Contains(Hint(err), "odooboat up") {
		t.Fatalf("err = %v, hint %q", err, Hint(err))
	}
	if len(f.pg.createRequests) != 0 {
		t.Error("a dataset was created")
	}
}

func TestModuleTestOldImage(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	f.pg.helperCommands = []string{"module"}
	if _, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	if len(f.pg.createRequests) != 0 {
		t.Error("a dataset was created")
	}
}

func TestModuleTestDatabaseWithKeep(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	for _, req := range []ModuleTestRequest{{Keep: true}, {Demo: true}} {
		req.Database, req.Modules = "demo", []string{"sale"}
		f.pg.calls = nil
		if _, err := f.test(context.Background(), req); !errors.Is(err, ErrModuleRefused) || len(f.pg.calls) != 0 {
			t.Errorf("err = %v after %d queries", err, len(f.pg.calls))
		}
	}
}

func TestModuleTestUpdatesInstalledModules(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	// The creation installed sale, as an auto_install module on 19.0.
	if _, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm", "sale"}}); err != nil {
		t.Fatal(err)
	}
	if len(f.raw) != 1 || !strings.Contains(f.raw[0], `"modules":["crm","sale"],"update":["sale"]`) {
		t.Errorf("requests = %v", f.raw)
	}
}

func TestModuleTestStatesUnreadable(t *testing.T) {
	f := newTestFixture(t, testReport(nil))
	f.pg.modules = nil
	f.pg.failStates = true
	_, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}, Keep: true})
	if err == nil || len(f.raw) != 0 {
		t.Fatalf("err = %v, jobs = %v", err, f.raw)
	}
	if left := f.throwaways(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func unfinished(r map[string]any) {
	r["ok"], r["unfinished"], r["modules"], r["totals"] = false, true, []any{}, map[string]any{}
	r["error"] = map[string]any{"type": "SystemExit", "message": "3", "traceback": "tb"}
}

// A helper that reports a sys.exit() ended before Odoo reset the states.
func TestModuleTestUnfinished(t *testing.T) {
	f := newTestFixture(t, testReport(unfinished))
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"sale"}, Database: "demo"})
	if !errors.Is(err, ErrModule) || !strings.Contains(err.Error(), "SystemExit") {
		t.Fatalf("err = %v", err)
	}
	reset, start := slices.Index(f.engine.calls, "sql reset"), slices.Index(f.engine.calls, "start "+f.odooName())
	if reset < 0 || start < reset {
		t.Errorf("calls = %v", f.engine.calls)
	}
	if len(result.Modules) != 1 || result.Modules[0].State != "installed" || result.Error == nil {
		t.Errorf("result = %+v", result)
	}

	f = newTestFixture(t, testReport(unfinished))
	result, err = f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}, Keep: true})
	if !errors.Is(err, ErrModule) || !slices.Contains(f.engine.calls, "sql reset") || !result.Kept || len(result.Modules) != 1 {
		t.Errorf("keep: err = %v, calls = %v, result = %+v", err, f.engine.calls, result)
	}
}

func TestModuleTestTagsOfAnotherModule(t *testing.T) {
	const warning = "no test ran for module sale, which --tags names: a run tests only the modules it installs or updates"
	f := newTestFixture(t, testReport(nil))
	result, err := f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}, Tags: "/sale,/crm:TestX,-/web,slow"})
	if err != nil || !slices.Equal(result.Warnings, []string{warning}) {
		t.Errorf("err = %v, warnings = %q", err, result.Warnings)
	}
	f = newTestFixture(t, testReport(noTests("crm")))
	result, err = f.test(context.Background(), ModuleTestRequest{Modules: []string{"crm"}, Tags: "/sale"})
	if !errors.Is(err, ErrTests) || !slices.Equal(result.Warnings, []string{warning}) {
		t.Errorf("err = %v, warnings = %q", err, result.Warnings)
	}
}

func TestTaggedModules(t *testing.T) {
	for tags, want := range map[string][]string{
		"/sale": {"sale"}, "slow/sale:TestA.test_b,+/crm.test_c,/sale": {"sale", "crm"}, "-/sale,standard,:TestA": nil,
		"/crm:TestA.test_b[/x,/y]": {"crm"}, "/srv/addons/sale/tests/test_a.py": nil,
	} {
		if got := taggedModules(tags); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", tags, got, want)
		}
	}
}
