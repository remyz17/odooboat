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
	fake = &fakeModules{result: app.ModuleResult{}, err: fmt.Errorf("%w: module crm not installed", app.ErrModule)}
	r = runModules(t, fake, "--output", "json", "module", "update", "crm")
	if r.code != ExitError || r.stdout != "" {
		t.Fatalf("refusal: exit %d, stdout %q", r.code, r.stdout)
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
