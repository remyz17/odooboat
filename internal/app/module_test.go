package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// fakeModule is a row of ir_module_module, with the modules it depends on.
type fakeModule struct {
	state, version string
	depends        []string
}

// moduleSQL answers the module scripts from p.modules.
func (p *pgFake) moduleSQL(call sqlCall) (string, int, bool) {
	switch call.script {
	case moduleStatesScript:
		if p.failStates {
			return "ERROR: injected\n", 1, true
		}
		type row struct {
			Name    string `json:"name"`
			State   string `json:"state"`
			Version string `json:"version"`
		}
		rows := []row{}
		for name, m := range p.modules {
			rows = append(rows, row{name, m.state, m.version})
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
		out, _ := json.Marshal(rows)
		return string(out) + "\n", 0, true
	case dependentsScript:
		wanted := strings.Split(call.vars["modules"], ",")
		found := map[string]bool{}
		for changed := true; changed; {
			changed = false
			for name, m := range p.modules {
				if found[name] || slices.Contains(wanted, name) || m.state == "uninstalled" || m.state == "uninstallable" || m.state == "to install" {
					continue
				}
				for _, dep := range m.depends {
					if slices.Contains(wanted, dep) || found[dep] {
						found[name], changed = true, true
						break
					}
				}
			}
		}
		names := []string{}
		for name := range found {
			names = append(names, name)
		}
		sort.Strings(names)
		out, _ := json.Marshal(names)
		return string(out) + "\n", 0, true
	case resetModuleStatesScript:
		for _, m := range p.modules {
			switch m.state {
			case "to remove", "to upgrade":
				m.state = "installed"
			case "to install":
				m.state = "uninstalled"
			}
		}
		return "", 0, true
	}
	return "", 0, false
}

// moduleRequest decodes the request copied with a job.
func moduleRequest(t *testing.T, files map[string][]byte) helperModuleRequest {
	t.Helper()
	var req helperModuleRequest
	if err := json.Unmarshal(files[envspec.RunDir+"/"+envspec.RequestFile], &req); err != nil {
		t.Fatalf("request: %v", err)
	}
	return req
}

// moduleReport is a helper result as the module command prints it.
func moduleReport(ok bool, modules []map[string]any, messages []map[string]any, failure map[string]any) string {
	if modules == nil {
		modules = []map[string]any{}
	}
	if messages == nil {
		messages = []map[string]any{}
	}
	out, _ := json.Marshal(map[string]any{"protocol": 1, "ok": ok, "modules": modules, "messages": messages,
		"messages_truncated": 0, "error": failure, "problems": []string{}})
	return string(out) + "\n"
}

// moduleFixture is an environment that is up with database demo and a
// helper that applies requests to the module table.
type moduleFixture struct {
	*lifecycleFixture
	pg       *pgFake
	requests []helperModuleRequest
}

func newModuleFixture(t *testing.T) *moduleFixture {
	f := &moduleFixture{lifecycleFixture: newLifecycle(t, newResourceEngine(t), "")}
	f.mustUp()
	f.pg = f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
	f.pg.modules = map[string]*fakeModule{
		"base": {state: "installed", version: "18.0.1.3"},
		"sale": {state: "installed", version: "18.0.1.0"},
		"crm":  {state: "uninstalled"},
	}
	f.pg.onScript = func(script string) {
		if script == resetModuleStatesScript {
			f.engine.calls = append(f.engine.calls, "sql reset")
		}
	}
	f.engine.jobRun = func(_ runtime.ContainerSpec, files map[string][]byte) (string, string, int) {
		req := moduleRequest(t, files)
		f.requests = append(f.requests, req)
		var reports []map[string]any
		for _, name := range req.Modules {
			m := f.pg.modules[name]
			before := m.state
			switch req.Action {
			case ModuleActionInstall:
				m.state, m.version = "installed", "18.0.1.0"
			case ModuleActionUninstall:
				m.state = "uninstalled"
			}
			reports = append(reports, map[string]any{"name": name, "requested": true, "before": before, "after": m.state,
				"version_before": "18.0.1.0", "version_after": m.version, "outcome": "updated"})
		}
		messages := []map[string]any{{"level": "warning", "logger": "odoo.addons.sale.models", "module": "sale",
			"message": "field defined twice", "traceback": "", "count": 2}}
		return moduleReport(true, reports, messages, nil), "INFO loading\n", 0
	}
	return f
}

func (f *moduleFixture) run(ctx context.Context, action ModuleAction, db string, modules ...string) (ModuleResult, error) {
	req := ModuleRequest{Selector: f.selector, Database: db, Modules: modules, Wait: WaitOptions{Policy: WaitFailFast}}
	switch action {
	case ModuleActionInstall:
		return f.service.ModuleInstall(ctx, req)
	case ModuleActionUninstall:
		return f.service.ModuleUninstall(ctx, req)
	}
	return f.service.ModuleUpdate(ctx, req)
}

func (f *moduleFixture) odooName() string {
	for name, c := range f.engine.containers {
		if runtime.DecodeOwnership(runtime.ResourceContainer, c.Labels).Ownership.Role == runtime.RoleOdoo {
			return name
		}
	}
	f.t.Fatal("no odoo container")
	return ""
}

func (f *moduleFixture) jobName() string {
	for _, call := range f.engine.calls {
		if name, ok := strings.CutPrefix(call, "create "); ok && strings.Contains(name, "-job-") {
			return name
		}
	}
	return ""
}

func TestModuleUpdate(t *testing.T) {
	f := newModuleFixture(t)
	odoo := f.odooName()
	portBefore := f.engine.containers[odoo].Ports
	r := &recorder{}
	f.engine.calls = nil
	result, err := f.service.ModuleUpdate(context.Background(), ModuleRequest{Selector: f.selector, Database: "demo",
		Modules: []string{"sale"}, Wait: WaitOptions{Policy: WaitFailFast}, Reporter: r})
	if err != nil {
		t.Fatal(err)
	}
	job := f.jobName()
	want := []string{"stop " + odoo, "create " + job, "copy " + job, "start " + job, "remove " + job, "start " + odoo}
	if !slices.Equal(f.engine.calls, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(f.engine.calls, "\n"), strings.Join(want, "\n"))
	}
	if len(f.requests) != 1 || f.requests[0].Action != ModuleActionUpdate || f.requests[0].Database != "demo" ||
		!slices.Equal(f.requests[0].Modules, []string{"sale"}) || f.requests[0].Protocol != 1 || f.requests[0].Confirmed == nil {
		t.Fatalf("requests = %+v", f.requests)
	}
	if !result.OK || !result.Ran || result.Database != "demo" || result.Action != ModuleActionUpdate {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Modules) != 1 || result.Modules[0].Name != "sale" || result.Modules[0].Outcome != "updated" ||
		result.Modules[0].VersionBefore != "18.0.1.0" {
		t.Errorf("modules = %+v", result.Modules)
	}
	if len(result.Messages) != 1 || result.Messages[0].Count != 2 || result.Messages[0].Module != "sale" {
		t.Errorf("messages = %+v", result.Messages)
	}
	after := f.engine.containers[odoo]
	if result.URL != odooURL(*after) || result.URL == "" {
		t.Errorf("url = %q, container %+v (ports before %v)", result.URL, after.Ports, portBefore)
	}
	var kinds []StepKind
	for _, s := range started(r.all()) {
		kinds = append(kinds, s.Kind)
	}
	for _, k := range []StepKind{StepStop, StepJob, StepStart, StepWait} {
		if !slices.Contains(kinds, k) {
			t.Errorf("step kinds %v lack %s", kinds, k)
		}
	}
	if got := stepOutputs(r.all(), StreamStderr); got != "INFO loading\n" {
		t.Errorf("job output = %q", got)
	}
}

func TestModuleUpdateNotInstalled(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.calls = nil
	_, err := f.run(context.Background(), ModuleActionUpdate, "demo", "crm")
	if !errors.Is(err, ErrModuleRefused) || !strings.Contains(Hint(err), "odooboat module install crm") {
		t.Fatalf("err = %v, hint %q", err, Hint(err))
	}
	if len(f.engine.calls) != 0 || len(f.requests) != 0 {
		t.Errorf("calls = %v", f.engine.calls)
	}
}

func TestModuleInstallAllInstalled(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.calls = nil
	result, err := f.run(context.Background(), ModuleActionInstall, "demo", "sale")
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.Ran || len(result.Modules) != 1 || result.Modules[0].Outcome != "unchanged" || result.URL == "" {
		t.Errorf("result = %+v", result)
	}
	if len(f.engine.calls) != 0 {
		t.Errorf("calls = %v", f.engine.calls)
	}
}

func TestModuleInstall(t *testing.T) {
	f := newModuleFixture(t)
	result, err := f.run(context.Background(), ModuleActionInstall, "demo", "sale", "crm")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.requests[0].Modules, []string{"crm"}) {
		t.Errorf("job modules = %v", f.requests[0].Modules)
	}
	var names []string
	for _, m := range result.Modules {
		names = append(names, m.Name+" "+m.Outcome)
	}
	if !slices.Equal(names, []string{"sale unchanged", "crm updated"}) {
		t.Errorf("modules = %v", names)
	}
}

func TestModuleUpdateFailed(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) {
		return moduleReport(false, nil, nil, map[string]any{"type": "ParseError", "message": "bad field", "traceback": "Traceback..."}),
			"ERROR boom\n", 1
	}
	f.engine.calls = nil
	result, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if !errors.Is(err, ErrModule) || !strings.Contains(err.Error(), "ParseError") {
		t.Fatalf("err = %v", err)
	}
	if !result.Ran || result.OK || result.Error == nil || result.Error.Type != "ParseError" || result.Error.Traceback != "Traceback..." {
		t.Errorf("result = %+v", result)
	}
	if last := f.engine.calls[len(f.engine.calls)-1]; last != "start "+f.odooName() {
		t.Errorf("calls = %v", f.engine.calls)
	}
}

const vectorHint = `add "vector" to postgresExtensions and run odooboat up; a database made before that gets it from odooboat db export, then odooboat db restore --replace --no-neutralize --keep-identity`

// vectorErrors are how a module that needs vector fails, and one that does not.
var vectorErrors = []struct{ kind, message, hint string }{
	{"InsufficientPrivilege", `permission denied to create extension "vector"`, vectorHint},
	{"UserError", "PostgreSQL extension 'vector' is required to enable RAG for AI agents.", vectorHint},
	{"InsufficientPrivilege", `permission denied to create extension "postgis"`, ""},
	{"ParseError", "bad vector field", ""},
}

func TestModuleInstallVectorHint(t *testing.T) {
	for _, tc := range vectorErrors {
		f := newModuleFixture(t)
		f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) {
			return moduleReport(false, nil, nil, map[string]any{"type": tc.kind, "message": tc.message, "traceback": "tb"}), "", 1
		}
		_, err := f.run(context.Background(), ModuleActionInstall, "demo", "stock")
		if !errors.Is(err, ErrModule) || !strings.HasSuffix(err.Error(), "module install failed: "+tc.kind+": "+tc.message) || Hint(err) != tc.hint {
			t.Errorf("err = %v (hint %q), want the hint %q", err, Hint(err), tc.hint)
		}
	}
}

func TestModuleUpdateNoResult(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) { return "", "Killed\n", 137 }
	f.engine.calls = nil
	result, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if !errors.Is(err, ErrModule) || !strings.Contains(err.Error(), "no readable result (exit 137)") {
		t.Fatalf("err = %v", err)
	}
	if !result.Ran {
		t.Error("Ran is false")
	}
	if f.engine.containers[f.odooName()].State != runtime.ContainerRunning {
		t.Error("odoo was not started again")
	}
}

// A sys.exit() in module code escapes Odoo's own reset of the states.
func TestModuleUpdateUnfinished(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) {
		return testReport(unfinished), "", 1
	}
	f.engine.calls = nil
	result, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if !errors.Is(err, ErrModule) || !strings.Contains(err.Error(), "SystemExit") {
		t.Fatalf("err = %v", err)
	}
	if !slices.Contains(f.engine.calls, "sql reset") || len(result.Modules) != 1 || result.Modules[0].After != "installed" {
		t.Errorf("calls = %v, result = %+v", f.engine.calls, result)
	}
}

func TestModuleUpdateInterrupted(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.jobBlock = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := f.engine.jobRun
	f.engine.jobRun = func(spec runtime.ContainerSpec, files map[string][]byte) (string, string, int) {
		time.AfterFunc(10*time.Millisecond, cancel) // once the job runs, however slow the machine
		return run(spec, files)
	}
	f.engine.calls = nil
	result, err := f.run(ctx, ModuleActionUpdate, "demo", "sale")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	job, odoo := f.jobName(), f.odooName()
	stop, remove := slices.Index(f.engine.calls, "stop "+job), slices.Index(f.engine.calls, "remove "+job)
	reset, start := slices.Index(f.engine.calls, "sql reset"), slices.Index(f.engine.calls, "start "+odoo)
	if stop < 0 || remove < stop || reset < remove || start < reset {
		t.Fatalf("calls = %v", f.engine.calls)
	}
	if _, ok := f.engine.containers[job]; ok {
		t.Error("job container left")
	}
	if f.engine.containers[odoo].State != runtime.ContainerRunning {
		t.Error("odoo not running")
	}
	if !result.Ran || len(result.Modules) != 1 || result.Modules[0].After != "installed" {
		t.Errorf("result = %+v", result)
	}
}

func TestModuleTransientReset(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.modules["stock"] = &fakeModule{state: "to upgrade", version: "18.0.1.0"}
	f.engine.calls = nil
	result, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if err != nil {
		t.Fatal(err)
	}
	reset, stop := slices.Index(f.engine.calls, "sql reset"), slices.Index(f.engine.calls, "stop "+f.odooName())
	if reset < 0 || stop < reset {
		t.Fatalf("calls = %v", f.engine.calls)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "stock") {
		t.Errorf("warnings = %q", result.Warnings)
	}
	if f.pg.modules["stock"].state != "installed" {
		t.Errorf("stock is %s", f.pg.modules["stock"].state)
	}
}

func TestModuleConfigDrift(t *testing.T) {
	f := newModuleFixture(t)
	f.rewrite("    options:\n      limit_time_real: \"240\"\n")
	f.engine.calls = nil
	_, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if !errors.Is(err, ErrConflict) || !strings.Contains(Hint(err), "odooboat up") {
		t.Fatalf("err = %v, hint %q", err, Hint(err))
	}
	if len(f.engine.calls) != 0 {
		t.Errorf("calls = %v", f.engine.calls)
	}
}

func TestModuleOldImage(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.helperCommands = nil
	f.pg.modules["stock"] = &fakeModule{state: "to upgrade"}
	f.engine.calls = nil
	_, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if !errors.Is(err, ErrConflict) || Hint(err) != "run odooboat up to rebuild the environment image, then retry" {
		t.Fatalf("err = %v, hint %q", err, Hint(err))
	}
	// Nothing changed: no stop, no job, and no reset of the states.
	if len(f.engine.calls) != 0 || len(f.requests) != 0 {
		t.Errorf("calls = %v, requests = %v", f.engine.calls, f.requests)
	}
}

func TestModuleReservedDatabase(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.dbs["ob-test-x"] = odooDatabase("18.0.1.3")
	if _, err := f.run(context.Background(), ModuleActionUpdate, "ob-test-x", "sale"); !errors.Is(err, ErrDatabase) {
		t.Fatalf("err = %v", err)
	}
	if _, err := f.run(context.Background(), ModuleActionUpdate, "nope", "sale"); !errors.Is(err, ErrDatabase) {
		t.Fatalf("missing database: err = %v", err)
	}
}

func TestModuleDedupe(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.modules["stock"] = &fakeModule{state: "installed", version: "18.0.1.0"}
	if _, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale", "stock", "sale"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.requests[0].Modules, []string{"sale", "stock"}) {
		t.Errorf("modules = %v", f.requests[0].Modules)
	}
}

func TestModuleInvalidNames(t *testing.T) {
	f := newModuleFixture(t)
	for _, modules := range [][]string{nil, {"Sale"}, {"sale-x"}} {
		if _, err := f.run(context.Background(), ModuleActionUpdate, "demo", modules...); !errors.Is(err, ErrModuleRefused) {
			t.Errorf("%v: err = %v", modules, err)
		}
	}
}

func TestModuleNotRunning(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.containers[f.odooName()].State = runtime.ContainerExited
	if _, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("err = %v", err)
	}
}

func TestModuleNotReadyAfterJob(t *testing.T) {
	f := newModuleFixture(t)
	run := f.engine.jobRun
	f.engine.jobRun = func(spec runtime.ContainerSpec, files map[string][]byte) (string, string, int) {
		f.engine.exitOnStart = runtime.RoleOdoo
		return run(spec, files)
	}
	result, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v", err)
	}
	if !result.Ran {
		t.Error("Ran is false")
	}
}

// The module's error is the cause, and the server's the consequence.
func TestModuleFailedAndNotReady(t *testing.T) {
	f := newModuleFixture(t)
	odooReadyTimeout = 2 * time.Second
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) {
		f.engine.probeOdoo = func() (string, int) { return serverError, 1 }
		return moduleReport(false, nil, nil, map[string]any{"type": "ModuleNotFoundError", "message": "No module named 'x'", "traceback": "tb"}), "", 1
	}
	result, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if !errors.Is(err, ErrModule) || errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "No module named 'x'") {
		t.Fatalf("err = %v", err)
	}
	if len(result.Problems) != 1 || !strings.Contains(result.Problems[0], "HTTP 500") {
		t.Errorf("problems = %q", result.Problems)
	}
}

func (f *moduleFixture) uninstall(confirm func(context.Context, string) (bool, error), modules ...string) (ModuleResult, error) {
	return f.service.ModuleUninstall(context.Background(), ModuleRequest{Selector: f.selector, Database: "demo", Modules: modules,
		Wait: WaitOptions{Policy: WaitFailFast}, Confirm: confirm})
}

func TestModuleUninstall(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.modules["a"] = &fakeModule{state: "installed", version: "18.0.1.0"}
	f.pg.modules["b"] = &fakeModule{state: "installed", version: "18.0.1.0", depends: []string{"a"}}
	var asked []string
	result, err := f.uninstall(func(_ context.Context, q string) (bool, error) {
		asked = append(asked, q)
		return true, nil
	}, "a")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"Uninstall a and their dependents b? Their data is deleted."}) {
		t.Errorf("asked %q", asked)
	}
	if !slices.Equal(f.requests[0].Confirmed, []string{"a", "b"}) || !slices.Equal(f.requests[0].Modules, []string{"a"}) {
		t.Errorf("request = %+v", f.requests[0])
	}
	if !result.OK || len(result.Modules) == 0 || result.Modules[0].After != "uninstalled" {
		t.Errorf("result = %+v", result)
	}
}

func TestModuleUninstallQuestionWithoutDependents(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.modules["a"] = &fakeModule{state: "installed", version: "18.0.1.0"}
	var asked string
	if _, err := f.uninstall(func(_ context.Context, q string) (bool, error) { asked = q; return true, nil }, "a", "sale"); err != nil {
		t.Fatal(err)
	}
	if asked != "Uninstall a, sale? Their data is deleted." {
		t.Errorf("asked %q", asked)
	}
}

func TestModuleUninstallRefused(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.calls = nil
	_, err := f.uninstall(func(context.Context, string) (bool, error) { return false, nil }, "sale")
	if !errors.Is(err, ErrNotConfirmed) {
		t.Fatalf("err = %v", err)
	}
	if _, err := f.uninstall(nil, "sale"); !errors.Is(err, ErrNotConfirmed) {
		t.Fatalf("nil confirm: err = %v", err)
	}
	if len(f.engine.calls) != 0 || len(f.requests) != 0 {
		t.Errorf("calls = %v", f.engine.calls)
	}
}

func TestModuleUninstallBase(t *testing.T) {
	f := newModuleFixture(t)
	r := &recorder{}
	calls := len(f.pg.calls)
	_, err := f.service.ModuleUninstall(context.Background(), ModuleRequest{Selector: f.selector, Modules: []string{"sale", "base"},
		Wait: WaitOptions{Policy: WaitFailFast}, Reporter: r, Confirm: func(context.Context, string) (bool, error) { return true, nil }})
	if !errors.Is(err, ErrModuleRefused) || !strings.Contains(err.Error(), "base cannot be uninstalled") {
		t.Fatalf("err = %v", err)
	}
	if len(f.pg.calls) != calls || len(r.all()) != 0 {
		t.Errorf("work done before the refusal: %d sql calls, events %v", len(f.pg.calls)-calls, r.all())
	}
}

func TestModuleUninstallNotInstalled(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.calls = nil
	asked := false
	result, err := f.uninstall(func(context.Context, string) (bool, error) { asked = true; return true, nil }, "crm")
	if err != nil {
		t.Fatal(err)
	}
	if asked || len(f.engine.calls) != 0 || !result.OK || result.Modules[0].Outcome != "unchanged" {
		t.Errorf("asked %v, calls %v, result %+v", asked, f.engine.calls, result)
	}
}

func TestModuleHelperDiedResetsStates(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) {
		// Odoo commits the transient state before loading, then the
		// process is killed.
		f.pg.modules["sale"].state = "to upgrade"
		return "", "Killed\n", 137
	}
	f.engine.calls = nil
	result, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if !errors.Is(err, ErrModule) {
		t.Fatalf("err = %v", err)
	}
	reset, start := slices.Index(f.engine.calls, "sql reset"), slices.Index(f.engine.calls, "start "+f.odooName())
	if reset < 0 || start < reset {
		t.Fatalf("calls = %v", f.engine.calls)
	}
	if f.pg.modules["sale"].state != "installed" {
		t.Errorf("sale is %s", f.pg.modules["sale"].state)
	}
	if len(result.Modules) != 1 || result.Modules[0].Name != "sale" || result.Modules[0].After != "installed" ||
		result.Modules[0].Outcome != "failed" {
		t.Errorf("modules = %+v", result.Modules)
	}
}

func TestModuleUninstallConfigDriftBeforeTheQuestion(t *testing.T) {
	f := newModuleFixture(t)
	f.rewrite("    options:\n      limit_time_real: \"240\"\n")
	asked := false
	_, err := f.uninstall(func(context.Context, string) (bool, error) { asked = true; return true, nil }, "sale")
	if !errors.Is(err, ErrConflict) || asked {
		t.Fatalf("err = %v, asked %v", err, asked)
	}
}

func TestModuleUninstallUnknown(t *testing.T) {
	f := newModuleFixture(t)
	f.engine.calls = nil
	asked := false
	_, err := f.uninstall(func(context.Context, string) (bool, error) { asked = true; return true, nil }, "sale", "sael")
	if !errors.Is(err, ErrModuleRefused) || !strings.Contains(err.Error(), `module sael unknown in database "demo"`) || asked {
		t.Fatalf("err = %v, asked %v", err, asked)
	}
	if len(f.engine.calls) != 0 {
		t.Errorf("calls = %v", f.engine.calls)
	}
}

// A refused operation changes nothing, the states a dead run left included.
func TestModuleRefusalsKeepTransientStates(t *testing.T) {
	no := func(context.Context, string) (bool, error) { return false, nil }
	for name, refused := range map[string]func(*moduleFixture) error{
		"not installed": func(f *moduleFixture) error {
			_, err := f.run(context.Background(), ModuleActionUpdate, "demo", "crm")
			return err
		},
		"config drift": func(f *moduleFixture) error {
			f.rewrite("    options:\n      limit_time_real: \"240\"\n")
			_, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
			return err
		},
		"not confirmed": func(f *moduleFixture) error { _, err := f.uninstall(no, "sale"); return err },
		"test of a module not installed": func(f *moduleFixture) error {
			_, err := f.service.ModuleTest(context.Background(), ModuleTestRequest{Selector: f.selector, Database: "demo",
				Modules: []string{"crm"}, Wait: WaitOptions{Policy: WaitFailFast}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModuleFixture(t)
			f.pg.modules["stock"] = &fakeModule{state: "to upgrade", version: "18.0.1.0"}
			if err := refused(f); err == nil {
				t.Fatal("not refused")
			}
			if f.pg.modules["stock"].state != "to upgrade" {
				t.Errorf("stock is %s", f.pg.modules["stock"].state)
			}
		})
	}
}

// Nothing to do for the requested module, but the states are still reset.
func TestModuleUnchangedStillResets(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.modules["stock"] = &fakeModule{state: "to upgrade", version: "18.0.1.0"}
	result, err := f.run(context.Background(), ModuleActionInstall, "demo", "sale")
	if err != nil || result.Ran || f.pg.modules["stock"].state != "installed" || len(result.Warnings) != 1 {
		t.Errorf("err = %v, stock is %s, result = %+v", err, f.pg.modules["stock"].state, result)
	}
}

// The question is asked before the reset: a dependent left "to remove" is
// installed again after it, so it must be in the question.
func TestModuleUninstallAsksForTransientDependents(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.modules["b"] = &fakeModule{state: "to remove", version: "18.0.1.0", depends: []string{"sale"}}
	f.pg.modules["c"] = &fakeModule{state: "to install", depends: []string{"sale"}}
	asked := ""
	if _, err := f.uninstall(func(_ context.Context, q string) (bool, error) { asked = q; return true, nil }, "sale"); err != nil {
		t.Fatal(err)
	}
	if asked != "Uninstall sale and their dependents b? Their data is deleted." {
		t.Errorf("asked %q", asked)
	}
}

// An interrupted run reports what it changed, dependencies included, as a
// finished one does.
func TestModuleReadBackListsEveryChange(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.modules["dep"] = &fakeModule{state: "uninstalled"}
	f.pg.modules["gone"] = &fakeModule{state: "installed", version: "18.0.1.0"}
	f.pg.modules["bumped"] = &fakeModule{state: "installed", version: "18.0.1.0"}
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) {
		*f.pg.modules["dep"] = fakeModule{state: "installed", version: "18.0.2.0"}
		*f.pg.modules["gone"] = fakeModule{state: "uninstalled"}
		f.pg.modules["bumped"].version = "18.0.1.1"
		f.pg.modules["listed"] = &fakeModule{state: "uninstalled"} // by update_list()
		f.pg.modules["crm"].state = "to install"
		return "", "Killed\n", 137
	}
	result, err := f.run(context.Background(), ModuleActionInstall, "demo", "crm")
	if !errors.Is(err, ErrModule) {
		t.Fatalf("err = %v", err)
	}
	want := []ModuleReport{
		{Name: "crm", Requested: true, Before: "uninstalled", After: "uninstalled", Outcome: "failed"},
		{Name: "bumped", Before: "installed", After: "installed", VersionBefore: "18.0.1.0", VersionAfter: "18.0.1.1", Outcome: "updated"},
		{Name: "dep", Before: "uninstalled", After: "installed", VersionAfter: "18.0.2.0", Outcome: "installed"},
		{Name: "gone", Before: "installed", After: "uninstalled", VersionBefore: "18.0.1.0", Outcome: "uninstalled"},
	}
	if !slices.Equal(result.Modules, want) {
		t.Errorf("modules = %+v", result.Modules)
	}
}
