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

// fakeModules answers module operations with a fixed result; uninstall
// asks for confirmation as the app does.
type fakeModules struct {
	requests []app.ModuleRequest
	actions  []app.ModuleAction
	result   app.ModuleResult
	err      error

	testRequests []app.ModuleTestRequest
	testResult   app.ModuleTestResult
}

func (f *fakeModules) ModuleTest(_ context.Context, req app.ModuleTestRequest) (app.ModuleTestResult, error) {
	f.testRequests = append(f.testRequests, req)
	return f.testResult, f.err
}

func (f *fakeModules) run(ctx context.Context, action app.ModuleAction, req app.ModuleRequest) (app.ModuleResult, error) {
	f.requests, f.actions = append(f.requests, req), append(f.actions, action)
	result := f.result
	result.Action = action
	if action == app.ModuleActionUninstall {
		if req.Confirm == nil {
			return result, fmt.Errorf("%w: no confirm", app.ErrNotConfirmed)
		}
		ok, err := req.Confirm(ctx, "Uninstall sale? Their data is deleted.")
		if err != nil {
			return result, err
		}
		if !ok {
			return result, fmt.Errorf("%w: nothing was uninstalled", app.ErrNotConfirmed)
		}
	}
	return result, f.err
}

func (f *fakeModules) ModuleInstall(ctx context.Context, req app.ModuleRequest) (app.ModuleResult, error) {
	return f.run(ctx, app.ModuleActionInstall, req)
}

func (f *fakeModules) ModuleUpdate(ctx context.Context, req app.ModuleRequest) (app.ModuleResult, error) {
	return f.run(ctx, app.ModuleActionUpdate, req)
}

func (f *fakeModules) ModuleUninstall(ctx context.Context, req app.ModuleRequest) (app.ModuleResult, error) {
	return f.run(ctx, app.ModuleActionUninstall, req)
}

func runModules(t *testing.T, modules ModuleService, args ...string) accessRun {
	t.Helper()
	var stdout, stderr bytes.Buffer
	deps := Dependencies{Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr, WorkingDir: t.TempDir(), Modules: modules}
	code := runRoot(context.Background(), NewRootCommand(deps), args, deps)
	return accessRun{code, stdout.String(), stderr.String()}
}

func okResult() app.ModuleResult {
	return app.ModuleResult{Environment: "default", Database: "demo", OK: true, URL: "http://127.0.0.1:5555",
		Modules:  []app.ModuleReport{{Name: "sale", Requested: true, Before: "installed", After: "installed", Outcome: "updated"}},
		Messages: []app.ModuleMessage{}, Problems: []string{}, Warnings: []string{}, Ran: true}
}

func TestModuleArgs(t *testing.T) {
	fake := &fakeModules{result: okResult()}
	if r := runModules(t, fake, "module", "update"); r.code != ExitUsage {
		t.Errorf("no names: exit %d", r.code)
	}
	r := runModules(t, fake, "module", "update", "Sale")
	if r.code != ExitUsage || !strings.Contains(r.stderr, `invalid module name "Sale": names match ^[a-z0-9_]+$`) {
		t.Errorf("bad name: exit %d, stderr %q", r.code, r.stderr)
	}
	if len(fake.requests) != 0 {
		t.Fatalf("requests = %+v", fake.requests)
	}
	r = runModules(t, fake, "module", "install", "sale", "-d", "demo")
	if r.code != 0 || len(fake.requests) != 1 {
		t.Fatalf("install: exit %d, stderr %q", r.code, r.stderr)
	}
	req := fake.requests[0]
	if req.Database != "demo" || strings.Join(req.Modules, ",") != "sale" || fake.actions[0] != app.ModuleActionInstall ||
		req.Wait != lockWait || req.Reporter == nil {
		t.Errorf("request = %+v", req)
	}
}

func TestModuleUninstallNeedsYes(t *testing.T) {
	fake := &fakeModules{result: okResult()}
	r := runModules(t, fake, "module", "uninstall", "sale")
	if r.code != ExitError || !strings.Contains(r.stderr, "pass --yes to uninstall without confirmation") {
		t.Fatalf("without a terminal: exit %d, stderr %q", r.code, r.stderr)
	}
	if r := runModules(t, fake, "module", "uninstall", "sale", "--yes"); r.code != 0 {
		t.Fatalf("--yes: exit %d, stderr %q", r.code, r.stderr)
	}
	if r := runModules(t, fake, "module", "update", "sale", "--yes"); r.code != ExitUsage {
		t.Fatalf("update --yes: exit %d", r.code)
	}
}

func TestModuleFailedPrintsResult(t *testing.T) {
	result := okResult()
	result.OK = false
	result.Error = &app.ModuleError{Type: "ParseError", Message: "bad field", Traceback: "Traceback..."}
	fake := &fakeModules{result: result, err: fmt.Errorf("%w: module update failed: ParseError: bad field", app.ErrModule)}
	r := runModules(t, fake, "--output", "json", "module", "update", "sale")
	var decoded struct {
		OK    bool `json:"ok"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if r.code != ExitError || json.Unmarshal([]byte(r.stdout), &decoded) != nil || decoded.OK || decoded.Error.Type != "ParseError" {
		t.Fatalf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if ErrorCode(fake.err) != "module" {
		t.Errorf("error code = %s", ErrorCode(fake.err))
	}

	// A refusal before the job prints no result.
	refusal := fmt.Errorf("%w: module crm not installed", app.ErrModuleRefused)
	if ErrorCode(refusal) != "module" || !strings.HasPrefix(refusal.Error(), "module operation refused: ") {
		t.Errorf("refusal %q has code %s", refusal, ErrorCode(refusal))
	}
	// What the command changed before it is still said.
	fake = &fakeModules{result: app.ModuleResult{Warnings: []string{"sale was reset"}}, err: refusal}
	r = runModules(t, fake, "--progress", "plain", "--output", "json", "module", "update", "crm")
	if r.code != ExitError || r.stdout != "" || !strings.Contains(r.stderr, "sale was reset") {
		t.Fatalf("refusal: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
}

func TestModuleExitCodes(t *testing.T) {
	for _, c := range []struct {
		err  error
		code int
	}{
		{app.ErrNotReady, ExitNotReady}, {app.ErrNotRunning, ExitNotRunning}, {app.ErrConflict, ExitConflict},
		{context.Canceled, ExitError},
	} {
		r := runModules(t, &fakeModules{err: c.err}, "module", "update", "sale")
		if r.code != c.code {
			t.Errorf("%v: exit %d, want %d", c.err, r.code, c.code)
		}
		if c.err == context.Canceled && !strings.Contains(r.stderr, "error: interrupted") {
			t.Errorf("interrupted: stderr %q", r.stderr)
		}
	}
}

func TestModuleTestArgs(t *testing.T) {
	fake := &fakeModules{}
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "expected at least one module name"},
		{[]string{"Sale"}, "invalid module name"},
		{[]string{"sale", "-d", "demo", "--keep"}, "--keep applies to a throwaway database, not to -d"},
		{[]string{"sale", "-d", "demo", "--demo"}, "--demo applies to a throwaway database, not to -d"},
		{[]string{"sale", "--tags", ""}, "--tags needs a value, such as /sale:TestSale.test_total"},
	} {
		r := runModules(t, fake, append([]string{"module", "test"}, c.args...)...)
		if r.code != ExitUsage || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%v: exit %d, stderr %q", c.args, r.code, r.stderr)
		}
	}
	if len(fake.testRequests) != 0 {
		t.Fatalf("requests = %+v", fake.testRequests)
	}
	if r := runModules(t, fake, "module", "test", "sale", "crm", "--tags", "/sale:T", "--demo", "--keep"); r.code != 0 {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	req := fake.testRequests[0]
	if strings.Join(req.Modules, ",") != "sale,crm" || req.Tags != "/sale:T" || !req.Demo || !req.Keep || req.Database != "" ||
		req.Wait != lockWait || req.Reporter == nil {
		t.Errorf("request = %+v", req)
	}
	if r := runModules(t, fake, "module", "test", "sale", "-d", "demo"); r.code != 0 || fake.testRequests[1].Database != "demo" {
		t.Errorf("exit %d, requests = %+v", r.code, fake.testRequests)
	}
}

func TestModuleTestExitCodes(t *testing.T) {
	err := fmt.Errorf("%w: 1 failed of 3 tests", app.ErrTests)
	fake := &fakeModules{testResult: app.ModuleTestResult{Database: "ob-test-1", Ran: true}, err: err}
	r := runModules(t, fake, "--output", "json", "module", "test", "sale")
	var decoded struct {
		Database string `json:"database"`
	}
	if r.code != ExitError || json.Unmarshal([]byte(r.stdout), &decoded) != nil || decoded.Database != "ob-test-1" ||
		!strings.Contains(r.stderr, "1 failed of 3 tests") {
		t.Fatalf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if ErrorCode(err) != "tests" {
		t.Errorf("code = %s", ErrorCode(err))
	}
	fake = &fakeModules{err: app.ErrConflict}
	if r := runModules(t, fake, "--output", "json", "module", "test", "sale"); r.code != ExitConflict || r.stdout != "" {
		t.Errorf("refusal: exit %d, stdout %q", r.code, r.stdout)
	}
}

func TestOtherMessagesAreBounded(t *testing.T) {
	result := okResult()
	for i := range 12 {
		result.Messages = append(result.Messages, app.ModuleMessage{Level: "warning", Logger: "odoo.modules.module",
			Module: fmt.Sprintf("m%02d", i), Message: "Missing `author` key", Count: 20 - i})
	}
	text := renderText(t, moduleText(result), unicodeCaps)
	if !strings.Contains(text, "other messages: m00 20, m01 19, m02 18, m03 17, m04 16, m05 15, m06 14, m07 13, 4 more modules 42\n") {
		t.Errorf("text = %s", text)
	}
}
