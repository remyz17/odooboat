package cli

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/remyz17/odooboat/internal/app"
	"github.com/remyz17/odooboat/internal/cli/ui"
	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/runtime"
	"github.com/remyz17/odooboat/internal/workspace"
	"gopkg.in/yaml.v3"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// testHome is the home directory text renderers see in tests.
const testHome = "/home/dev"

func renderText(t *testing.T, view textRenderer, caps ui.Capabilities) string {
	t.Helper()
	var b bytes.Buffer
	if err := view.RenderText(ui.NewPrinter(&b, caps, testHome)); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func goldenText(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "text", name+".golden")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if got != string(want) {
		t.Fatalf("%s differs:\n%s\nwant:\n%s", name, got, want)
	}
}

var unicodeCaps = ui.Capabilities{Unicode: true}

const masterPasswordWarning = "no masterPassword is configured: Odoo's database manager uses its default master password"

func container(role runtime.Role, name, state string) app.ResourceReport {
	return app.ResourceReport{Kind: runtime.ResourceContainer, Role: role, Name: name, State: state}
}

func volume(role runtime.Role, name string) app.ResourceReport {
	return app.ResourceReport{Kind: runtime.ResourceVolume, Role: role, Name: name}
}

func runningStatus() app.StatusResult {
	return app.StatusResult{
		Environment: "dev", Bound: true, EnvironmentID: "1a2b3c4d-0000", Running: true, URL: "http://127.0.0.1:54321",
		Resources: []app.ResourceReport{
			volume(runtime.RoleOdooData, "ob-myproject-dev-odoo-data-1a2b3c4d"),
			container(runtime.RolePostgres, "ob-myproject-dev-postgres-1a2b3c4d", "running"),
			{Kind: runtime.ResourceNetwork, Role: runtime.RoleEnvironment, Name: "ob-myproject-dev-environment-1a2b3c4d"},
			container(runtime.RoleOdoo, "ob-myproject-dev-odoo-1a2b3c4d", "running"),
			volume(runtime.RolePostgresData, "ob-myproject-dev-postgres-data-1a2b3c4d"),
		},
		Orphans:  []app.ResourceReport{},
		Warnings: []string{masterPasswordWarning},
	}
}

// adrStatus is the example of ADR 0011 §8.
const adrStatus = `dev  ● running
  url        http://127.0.0.1:54321
  odoo       running   ob-myproject-dev-odoo-1a2b3c4d
  postgres   running   ob-myproject-dev-postgres-1a2b3c4d
  volumes    ob-myproject-dev-postgres-data-1a2b3c4d, ob-myproject-dev-odoo-data-1a2b3c4d
  ⚠ no masterPassword is configured: Odoo's database manager uses its default master password
`

func TestStatusText(t *testing.T) {
	running := runningStatus()
	if got := renderText(t, statusText(running), unicodeCaps); got != adrStatus {
		t.Fatalf("running status:\n%s\nwant the ADR 0011 §8 example:\n%s", got, adrStatus)
	}

	// The application sets the URL whenever Odoo runs, and Running only
	// when PostgreSQL runs too.
	partial := runningStatus()
	partial.Running = false
	partial.Resources[1].State = "exited (1)"

	odooOnly := runningStatus()
	odooOnly.Running = false
	odooOnly.Resources = slices.Delete(slices.Clone(odooOnly.Resources), 1, 2)
	partial.Orphans = []app.ResourceReport{container(runtime.RoleOdoo, "ob-myproject-old-odoo-9f8e7d6c", "exited (0)")}

	stopped := runningStatus()
	stopped.Running, stopped.URL = false, ""
	stopped.Resources[1].State, stopped.Resources[3].State = "exited (0)", "exited (0)"

	down := runningStatus()
	down.Running, down.URL = false, ""
	down.Resources = []app.ResourceReport{down.Resources[0], down.Resources[4]}

	notBound := app.StatusResult{Environment: "dev", Resources: []app.ResourceReport{}, Orphans: []app.ResourceReport{},
		Warnings: []string{masterPasswordWarning}}

	for name, result := range map[string]app.StatusResult{
		"status_running": running, "status_partial": partial, "status_odoo_only": odooOnly, "status_stopped": stopped,
		"status_down": down, "status_not_bound": notBound,
	} {
		t.Run(name, func(t *testing.T) {
			got := renderText(t, statusText(result), unicodeCaps)
			goldenText(t, name, got)
			if !result.Running && (strings.Contains(got, "url") || strings.Contains(got, "running\n")) {
				t.Fatalf("%s claims a running environment:\n%s", name, got)
			}
		})
	}
}

var ansiSequence = regexp.MustCompile("\x1b\\[[0-9;]*m")

// asciiSymbols maps each Unicode state symbol to its ASCII form.
var asciiSymbols = strings.NewReplacer("●", "*", "✓", "+", "○", "-", "⚠", "!", "✗", "x")

func TestTextLayoutIgnoresCapabilities(t *testing.T) {
	want := renderText(t, statusText(runningStatus()), ui.Capabilities{})
	for _, caps := range []ui.Capabilities{{Color: true}, {Unicode: true}, {Color: true, Unicode: true}} {
		got := asciiSymbols.Replace(ansiSequence.ReplaceAllString(renderText(t, statusText(runningStatus()), caps), ""))
		if got != want {
			t.Errorf("%+v:\n%s\nwant:\n%s", caps, got, want)
		}
	}
}

func withAction(r app.ResourceReport, action app.Action) app.ResourceReport {
	r.Action, r.State = action, ""
	return r
}

const (
	envImage      = "odooboat/environment:247d32734a9d17c8553bccc0c92c1fdcd51c0ab4c07a8013a1aee81097837b5e"
	postgresImage = "docker.io/library/postgres:16-bookworm@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func upResult(action app.Action, reused, pulled bool, warnings []string) app.UpResult {
	var resources []app.ResourceReport
	for _, r := range runningStatus().Resources {
		resources = append(resources, withAction(r, action))
	}
	return app.UpResult{
		Environment: "dev", URL: "http://127.0.0.1:54321",
		Odoo:      app.UpImage{Image: envImage, ImageID: "sha256:feedface", Reused: reused},
		Postgres:  app.UpImage{Image: postgresImage, Pulled: pulled},
		Resources: resources, Warnings: warnings,
	}
}

func TestUpText(t *testing.T) {
	for name, result := range map[string]app.UpResult{
		"up_created": upResult(app.ActionCreated, false, true, []string{masterPasswordWarning}),
		"up_kept":    upResult(app.ActionKept, true, false, nil),
		"up_database": func() app.UpResult {
			r := upResult(app.ActionCreated, false, false, nil)
			r.Database = &app.UpDatabase{Name: "demo", Action: app.ActionCreated, Series: "18.0"}
			return r
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			got := renderText(t, upText(result), unicodeCaps)
			goldenText(t, name, got)
			if lines := strings.Split(got, "\n"); !strings.HasPrefix(lines[1], "  url ") {
				t.Fatalf("first row %q, want the URL", lines[1])
			}
		})
	}
}

func TestDownText(t *testing.T) {
	status := runningStatus().Resources
	down := app.DownResult{Environment: "dev",
		Removed: []app.ResourceReport{withAction(status[3], app.ActionRemoved), withAction(status[1], app.ActionRemoved), withAction(status[2], app.ActionRemoved)},
		Kept:    []app.ResourceReport{volume(runtime.RolePostgresData, status[4].Name), volume(runtime.RoleOdooData, status[0].Name)},
		Skipped: []app.ResourceReport{},
	}
	skipped := down
	skipped.Removed = down.Removed[1:]
	skipped.Skipped = []app.ResourceReport{{Kind: runtime.ResourceContainer, Role: runtime.RoleOdoo, Name: status[3].Name, Reason: "claim read-only"}}
	for name, result := range map[string]app.DownResult{"down": down, "down_skipped": skipped} {
		t.Run(name, func(t *testing.T) {
			goldenText(t, name, renderText(t, downText(result), unicodeCaps))
		})
	}
}

func buildResult() app.EnvironmentBuildResult {
	return app.EnvironmentBuildResult{
		Environment: "dev", Image: envImage, ImageID: "sha256:0123456789abcdef0123456789abcdef", Reused: true,
		Base:   app.BuildBase{Reference: "ghcr.io/remyz17/odooboat-base:18.0-py3.12@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"},
		Series: "18.0", Python: "3.12", PostgresClient: 16, Unsupported: []config.Dimension{}, SourceMode: "mount",
		Community:  app.BuildSource{Path: testHome + "/src/odoo", Series: "18.0"},
		Enterprise: &app.BuildSource{Path: testHome + "/src/enterprise", Series: "18.0"},
	}
}

func TestBuildText(t *testing.T) {
	built := buildResult()
	built.Reused, built.Base.Pulled, built.SourceMode = false, true, "embedded"
	built.Python, built.Unsupported = "3.13", []config.Dimension{config.DimensionPython}
	built.Community = app.BuildSource{Git: "https://github.com/odoo/odoo.git", Commit: "0123456789abcdef0123456789abcdef01234567", Series: "18.0"}
	for name, result := range map[string]app.EnvironmentBuildResult{"build_reused": buildResult(), "build_built": built} {
		t.Run(name, func(t *testing.T) {
			goldenText(t, name, renderText(t, buildText(result), unicodeCaps))
		})
	}
}

func TestTextIsASCIIWithoutUnicode(t *testing.T) {
	for name, view := range map[string]textRenderer{
		"status": statusText(runningStatus()), "up": upText(upResult(app.ActionCreated, false, true, []string{"w"})),
		"build": buildText(buildResult()),
	} {
		for _, r := range renderText(t, view, ui.Capabilities{}) {
			if r > 127 {
				t.Errorf("%s: non-ASCII %q without Unicode", name, r)
				break
			}
		}
	}
}

func TestInspectText(t *testing.T) {
	explain := app.ExplainResult{Field: "odooVersion", Value: "18.0",
		Winner: config.SourceRef{Kind: config.SourceInvocation, Field: "odooVersion"},
		Overridden: []config.SourceRef{
			{Kind: config.SourceEnvironment, Path: testHome + "/shop/odooboat.yaml", Line: 12, Column: 18, Field: "environments.dev.odooVersion"},
			{Kind: config.SourceProject, Path: testHome + "/shop/odooboat.yaml", Line: 4, Column: 16, Field: "project.odooVersion"},
		},
	}
	current := app.WorkspaceShowResult{Status: app.WorkspaceStatusCurrent, WorkspaceID: "0f1e2d3c-4b5a-6978-8a9b-0c1d2e3f4a5b",
		WorkspaceRoot: testHome + "/shop", ProjectFile: testHome + "/shop/odooboat.yaml", StateFile: testHome + "/shop/.odooboat/state.json"}
	moved := current
	moved.Status, moved.PreviousRoot = app.WorkspaceStatusMoved, "/srv/old/shop"
	matches := true
	differs := false
	desired := workspace.Connection{Alias: "local", Kind: "docker", Context: "desktop-linux"}
	bound := app.EnvironmentShowResult{
		WorkspaceID: current.WorkspaceID, WorkspaceStatus: app.WorkspaceStatusCurrent, EnvironmentID: "1a2b3c4d", Environment: "dev",
		Bound: true, DesiredConnection: desired, BoundConnection: &desired, Matches: &matches,
		Engine: &workspace.EngineRecord{Source: "docker-info", Value: "sha256:0123456789abcdef0123"},
		Runtime: app.RuntimeReport{Series: "18.0", Python: "3.12", Postgres: 16, Unsupported: []config.Dimension{config.DimensionPostgres},
			Source: app.SourceReport{Declared: true, Mode: "mount",
				Community:  &app.SourceInspection{Path: testHome + "/src/odoo", DetectedSeries: "18.0", Matches: &matches},
				Enterprise: &app.SourceInspection{Path: testHome + "/src/enterprise", DetectedSeries: "17.0", Matches: &differs}}},
	}
	notBound := app.EnvironmentShowResult{WorkspaceStatus: app.WorkspaceStatusUninitialized, Environment: "dev", DesiredConnection: desired,
		Runtime: app.RuntimeReport{Series: "18.0", Python: "3.12", Postgres: 16, Unsupported: []config.Dimension{},
			Source: app.SourceReport{Declared: true, Mode: "embedded",
				Community: &app.SourceInspection{Git: "https://github.com/odoo/odoo.git", Commit: "0123456789abcdef0123456789abcdef01234567",
					Note: "embedded sources are inspected when the environment image is built"}}}}
	for name, view := range map[string]textRenderer{
		"explain_overridden": explainText(explain), "workspace_current": workspaceShowText(current), "workspace_moved": workspaceShowText(moved),
		"environment_bound": environmentShowText(bound), "environment_not_bound": environmentShowText(notBound),
	} {
		t.Run(name, func(t *testing.T) { goldenText(t, name, renderText(t, view, unicodeCaps)) })
	}
}

func TestExplainTextHidesSecret(t *testing.T) {
	root, base := cliStateProject(t)
	project := "schema: 1\nproject:\n  name: demo\n  odooVersion: \"18.0\"\n  runtimeConnection: local\n  odoo:\n    masterPassword:\n      literal: s3cret\n"
	if err := os.WriteFile(filepath.Join(root, "odooboat.yaml"), []byte(project), 0o600); err != nil {
		t.Fatal(err)
	}
	text := execute(t, root, append(base, "config", "explain", "odoo.masterPassword", "-o", "text")...)
	asYAML := execute(t, root, append(base, "config", "explain", "odoo.masterPassword", "-o", "yaml")...)
	var explained struct {
		Value string `yaml:"value"`
	}
	if text.err != nil || asYAML.err != nil || yaml.Unmarshal([]byte(asYAML.stdout), &explained) != nil {
		t.Fatalf("explain: %v, %v, %q", text.err, asYAML.err, asYAML.stdout)
	}
	if strings.Contains(text.stdout, "s3cret") || !strings.HasPrefix(text.stdout, "odoo.masterPassword  "+explained.Value+"\n") {
		t.Fatalf("text = %q, want the value %q and never the secret", text.stdout, explained.Value)
	}
}

func TestDuplicateWorkspacePrintsTextThenFails(t *testing.T) {
	root, base := cliStateProject(t)
	if bind := execute(t, root, append(base, "environment", "bind")...); bind.err != nil {
		t.Fatal(bind.err)
	}
	copyRoot := filepath.Join(t.TempDir(), "copy")
	copyTreeCLI(t, root, copyRoot)
	copyArgs := []string{"--user-config", filepath.Join(copyRoot, "user.yaml"), "-o", "text"}
	for command, headline := range map[string]string{"workspace": "workspace  ! duplicate", "environment": "default  "} {
		result := execute(t, copyRoot, append(copyArgs, command, "show")...)
		first, _, _ := strings.Cut(result.stdout, "\n")
		if ExitCode(result.err) != ExitState || !strings.HasPrefix(first, headline) || !strings.Contains(result.stdout, "duplicate") {
			t.Errorf("%s show: exit %d, stdout %q", command, ExitCode(result.err), result.stdout)
		}
	}
}

func moduleTextResult() app.ModuleResult {
	return app.ModuleResult{Environment: "dev", Database: "demo", Action: app.ModuleActionUpdate, OK: true,
		URL: "http://127.0.0.1:54321",
		Modules: []app.ModuleReport{
			{Name: "sale", Requested: true, Before: "installed", After: "installed", VersionBefore: "18.0.1.0", VersionAfter: "18.0.1.1", Outcome: "updated"},
			{Name: "stock", Requested: true, Before: "installed", After: "installed", VersionBefore: "18.0.1.2", VersionAfter: "18.0.1.2", Outcome: "updated"},
			{Name: "sale_stock", Before: "uninstalled", After: "installed", VersionAfter: "18.0.1.0", Outcome: "installed"},
		},
		Messages: []app.ModuleMessage{
			{Level: "warning", Logger: "odoo.addons.mail.models", Module: "mail", Message: "deprecated call", Count: 4},
			{Level: "error", Logger: "odoo.addons.sale.models.sale_order", Module: "sale", Message: "field defined twice",
				Traceback: "Traceback (most recent call last):\n  File \"x.py\", line 1", Count: 3},
			{Level: "warning", Logger: "odoo.addons.mail.controllers", Module: "mail", Message: "markdown2 is not installed", Count: 1},
			{Level: "warning", Logger: "odoo.modules.module", Message: "missing license", Count: 2},
		},
		Problems: []string{}, Warnings: []string{"module stock was left in a transient state by an interrupted run and was reset"}}
}

func TestModuleText(t *testing.T) {
	failed := moduleTextResult()
	failed.OK, failed.Messages, failed.Warnings, failed.MessagesTruncated = false, nil, nil, 12
	failed.Modules = []app.ModuleReport{{Name: "sale", Requested: true, Before: "installed", After: "installed",
		VersionBefore: "18.0.1.0", VersionAfter: "18.0.1.0", Outcome: "failed"}}
	failed.Error = &app.ModuleError{Type: "ParseError", Message: "while parsing views.xml:3",
		Traceback: "Traceback (most recent call last):\n  File \"loading.py\", line 9\nodoo.tools.convert.ParseError: while parsing views.xml:3"}
	for name, result := range map[string]app.ModuleResult{"module_updated": moduleTextResult(), "module_failed": failed} {
		t.Run(name, func(t *testing.T) {
			goldenText(t, name, renderText(t, moduleText(result), unicodeCaps))
		})
	}
}

func TestModuleTestText(t *testing.T) {
	passed := app.ModuleTestResult{Environment: "dev", Database: "ob-test-4f2a9c01", Throwaway: true, Kept: true, OK: true,
		URL: "http://127.0.0.1:54321",
		Modules: []app.ModuleTestReport{
			{Name: "sale_custom", Requested: true, State: "installed", TestCounts: app.TestCounts{Run: 41, Passed: 41, Duration: 12.41}}}}
	failed := app.ModuleTestResult{Environment: "dev", Database: "ob-test-4f2a9c01", Throwaway: true,
		Modules: []app.ModuleTestReport{
			{Name: "sale_custom", Requested: true, State: "installed",
				TestCounts: app.TestCounts{Run: 45, Passed: 40, Failed: 2, Errors: 1, Skipped: 3, Duration: 12.4}},
			{Name: "crm", TestCounts: app.TestCounts{Run: 1, Passed: 1, Duration: 0.04}}},
		Failures: []app.TestFailure{
			{Test: "TestDiscount.test_rounding", Module: "sale_custom", Phase: "at_install", Kind: "failure", File: "tests/test_discount.py", Line: 57,
				Message: "AssertionError: 10.01 != 10.0", Traceback: "Traceback (most recent call last):\n  File \"test_discount.py\", line 57"},
			{Test: "TestDiscount.test_all (i=1)", Module: "sale_custom", Phase: "at_install", Kind: "failure", File: "tests/test_discount.py", Line: 70,
				Message: "AssertionError: lists differ\n- a\n+ b"},
			{Test: "TestSetup.setUpClass", Module: "sale_custom", Phase: "post_install", Kind: "error", File: "tests/test_setup.py", Line: 9,
				Message: "RuntimeError: setup boom"}},
		FailuresTruncated: 3,
		Skips: []app.TestSkip{
			{Reason: "Chrome executable not found", Count: 2, Tests: []string{"TestUi.test_a", "TestUi.test_b"}},
			{Reason: "needs demo data", Count: 1, Tests: []string{"TestDemo.setUpClass"}}},
		Messages: []app.ModuleMessage{
			{Level: "error", Logger: "odoo.addons.sale_custom.models", Module: "sale_custom", Message: "logged by a test", Count: 1},
			{Level: "warning", Logger: "odoo.addons.mail", Module: "mail", Message: "deprecated", Count: 4}}}
	noTests := app.ModuleTestResult{Environment: "dev", Database: "demo", OK: true, URL: "http://127.0.0.1:54321",
		Modules:  []app.ModuleTestReport{{Name: "sale_custom", Requested: true, State: "installed"}},
		Warnings: []string{"no test ran for module sale_custom", `database "demo" was updated by the test run`}}
	loadError := app.ModuleTestResult{Environment: "dev", Database: "ob-test-4f2a9c01", Throwaway: true,
		Modules: []app.ModuleTestReport{{Name: "sale_custom", Requested: true, State: "uninstalled"}},
		Error:   &app.ModuleError{Type: "ParseError", Message: "bad view", Traceback: "Traceback (most recent call last):\n  File \"x.py\", line 1"}}
	for name, result := range map[string]app.ModuleTestResult{"module_test_passed": passed, "module_test_failed": failed,
		"module_test_no_tests": noTests, "module_test_error": loadError} {
		t.Run(name, func(t *testing.T) {
			goldenText(t, name, renderText(t, moduleTestText(result), unicodeCaps))
		})
	}
	// A helper that died left no failure to show: the run failed, not a test.
	if got := renderText(t, moduleTestText(app.ModuleTestResult{Database: "demo"}), unicodeCaps); !strings.Contains(got, "test run failed") {
		t.Errorf("died: %q", got)
	}
}
