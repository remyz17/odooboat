package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// ErrTests: the tests ran and are not green, or none matched (ADR 0014 §6).
var ErrTests = errors.New("tests failed")

const OperationModuleTest Operation = "module test"

type ModuleTestRequest struct {
	Selector Selector
	// Database is the dataset to update and test; empty runs the tests on
	// a throwaway one. The selection of ADR 0012 §2 does not apply: a run
	// never changes a dataset that was not named.
	Database string
	Modules  []string
	// Tags is Odoo's --test-tags; empty selects the tests of Modules.
	Tags string
	// Demo and Keep apply to a throwaway dataset only.
	Demo, Keep bool
	Wait       WaitOptions
	Reporter   Reporter
}

// TestCounts counts test methods; an error or skip of a whole class counts
// too, without a run (ADR 0014 §5).
type TestCounts struct {
	Run      int     `yaml:"run" json:"run"`
	Passed   int     `yaml:"passed" json:"passed"`
	Failed   int     `yaml:"failed" json:"failed"`
	Errors   int     `yaml:"errors" json:"errors"`
	Skipped  int     `yaml:"skipped" json:"skipped"`
	Duration float64 `yaml:"duration" json:"duration"`
}

// none reports whether nothing was selected.
func (c TestCounts) none() bool {
	return c.Run == 0 && c.Failed == 0 && c.Errors == 0 && c.Skipped == 0
}

// ModuleTestReport is one module: a requested one, or one whose tests ran.
type ModuleTestReport struct {
	Name       string `yaml:"name" json:"name"`
	Requested  bool   `yaml:"requested" json:"requested"`
	State      string `yaml:"state" json:"state"`
	Version    string `yaml:"version" json:"version"`
	TestCounts `yaml:",inline"`
}

// TestFailure is a failed test, subtest, or class setup.
type TestFailure struct {
	// Test is Class.method, with the parameters of a subtest, or
	// Class.setUpClass.
	Test   string `yaml:"test" json:"test"`
	Module string `yaml:"module" json:"module"`
	// Phase is at_install or post_install; Kind is failure or error.
	Phase string `yaml:"phase" json:"phase"`
	Kind  string `yaml:"kind" json:"kind"`
	// File is relative to the module's directory.
	File      string `yaml:"file" json:"file"`
	Line      int    `yaml:"line" json:"line"`
	Message   string `yaml:"message" json:"message"`
	Traceback string `yaml:"traceback" json:"traceback"`
}

// TestSkip groups the tests skipped for one reason.
type TestSkip struct {
	Reason string   `yaml:"reason" json:"reason"`
	Count  int      `yaml:"count" json:"count"`
	Tests  []string `yaml:"tests" json:"tests"`
}

type ModuleTestResult struct {
	Environment string `yaml:"environment" json:"environment"`
	Database    string `yaml:"database" json:"database"`
	// Throwaway: the dataset was created for this run. Kept: it still
	// exists.
	Throwaway         bool               `yaml:"throwaway" json:"throwaway"`
	Kept              bool               `yaml:"kept" json:"kept"`
	OK                bool               `yaml:"ok" json:"ok"`
	Totals            TestCounts         `yaml:"totals" json:"totals"`
	Modules           []ModuleTestReport `yaml:"modules" json:"modules"`
	Failures          []TestFailure      `yaml:"failures" json:"failures"`
	FailuresTruncated int                `yaml:"failuresTruncated" json:"failuresTruncated"`
	Skips             []TestSkip         `yaml:"skips" json:"skips"`
	Messages          []ModuleMessage    `yaml:"messages" json:"messages"`
	MessagesTruncated int                `yaml:"messagesTruncated" json:"messagesTruncated"`
	Error             *ModuleError       `yaml:"error,omitempty" json:"error,omitempty"`
	URL               string             `yaml:"url,omitempty" json:"url,omitempty"`
	Problems          []string           `yaml:"problems" json:"problems"`
	Warnings          []string           `yaml:"warnings" json:"warnings"`
	// Ran is true once the job ran: the result is then worth printing even
	// with an error.
	Ran         bool                       `yaml:"-" json:"-"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

// helperTestRequest is the request of the helper's test command.
type helperTestRequest struct {
	Protocol int      `json:"protocol"`
	Database string   `json:"database"`
	Modules  []string `json:"modules"`
	// Update are the modules already installed; the others are installed.
	Update []string `json:"update"`
	Tags   string   `json:"tags"`
}

// helperTestReport is the result of the helper's test command.
type helperTestReport struct {
	Protocol          int                `json:"protocol"`
	OK                bool               `json:"ok"`
	Totals            TestCounts         `json:"totals"`
	Modules           []ModuleTestReport `json:"modules"`
	Failures          []TestFailure      `json:"failures"`
	FailuresTruncated int                `json:"failures_truncated"`
	Skips             []TestSkip         `json:"skips"`
	Messages          []ModuleMessage    `json:"messages"`
	MessagesTruncated int                `json:"messages_truncated"`
	Error             *ModuleError       `json:"error"`
	Problems          []string           `json:"problems"`
	Unfinished        bool               `json:"unfinished"` // as in helperModuleReport
}

// ModuleTest runs the tests of modules (ADR 0014): on a throwaway dataset
// next to the running server, or on req.Database with odoo stopped.
func (s WorkspaceService) ModuleTest(ctx context.Context, req ModuleTestRequest) (ModuleTestResult, error) {
	result := ModuleTestResult{Modules: []ModuleTestReport{}, Failures: []TestFailure{}, Skips: []TestSkip{},
		Messages: []ModuleMessage{}, Problems: []string{}, Warnings: []string{}}
	if req.Database != "" && (req.Keep || req.Demo) {
		return result, fmt.Errorf("%w: keep and demo apply to a throwaway database, not to %q", ErrModuleRefused, req.Database)
	}
	modules, err := moduleNames(ModuleActionUpdate, req.Modules)
	if err != nil {
		return result, err
	}
	if err := s.requireStarted(req.Selector); err != nil {
		return result, err
	}
	t := newTracker(req.Reporter)
	err = s.withEnvironment(ctx, req.Selector, OperationModuleTest, req.Wait, req.Reporter, func(ctx context.Context, env LockedEnvironment) error {
		result.Environment, result.Preferences = env.Name, env.Preferences
		je, err := s.openJobEnvironment(ctx, env, "test", t)
		result.Warnings = append(result.Warnings, je.warnings...)
		if err != nil {
			return err
		}
		if err := je.b.removeLeftoverThrowaways(ctx, je.pg, je.odoo, t); err != nil {
			return err
		}
		if req.Database == "" {
			return s.testThrowaway(ctx, je, modules, req, t, &result)
		}
		return s.testExisting(ctx, je, modules, req, t, &result)
	})
	return result, err
}

func testSubject(modules []string) Subject {
	return Subject{Kind: ResourceModules, Name: "test " + strings.Join(modules, ",")}
}

// testThrowaway installs and tests modules on a dataset created for the
// run, which the server never sees (ADR 0014 §2).
func (s WorkspaceService) testThrowaway(ctx context.Context, je jobEnvironment, modules []string, req ModuleTestRequest,
	t *tracker, result *ModuleTestResult) error {
	b, pg, odoo := je.b, je.pg, je.odoo
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return err
	}
	db, err := reservedName(throwawayPrefix, dbs)
	if err != nil {
		return err
	}
	// Before the creation, so that a changed configuration costs nothing.
	desired, err := s.desiredFor(je)
	if err != nil {
		return err
	}
	if err := s.createThrowaway(ctx, b, pg, odoo, db, req.Demo, t); err != nil {
		return err
	}
	result.Database, result.Throwaway = db, true

	finished := false
	var job envspec.Container
	// The creation installs base, and on 19.0 and 20.0 every module
	// installed automatically with it.
	installed, runErr := b.installedModules(ctx, pg, db, modules)
	if runErr == nil {
		job, runErr = je.jobFor(desired, "test", "", helperTestRequest{Protocol: helperProtocol, Database: db, Modules: modules,
			Update: installed, Tags: req.Tags})
	}
	if runErr == nil {
		result.Ran = true
		run := t.start("", StepJob, testSubject(modules))
		var out jobOutput
		if out, runErr = runJob(ctx, je.stores.containers, job, run); runErr == nil {
			finished, runErr = applyTestReport(result, out, req.Tags)
		}
		run.finish(ctx, runErr)
	}

	var endErr error
	keep := req.Keep && result.Ran
	if keep && ctx.Err() == nil {
		if endErr = s.keepTested(ctx, je, db, finished); endErr == nil {
			result.Kept, result.URL = true, odooURL(odoo)
			if !finished {
				result.Modules = b.readBackTested(ctx, pg, db, modules)
			}
		}
	}
	if ctx.Err() != nil || !keep { // an interrupted dataset is of no use
		endErr = b.dropThrowaway(ctx, pg, odoo, db, t)
	}
	if ctx.Err() != nil {
		runErr = ctx.Err()
	}
	if runErr != nil && endErr != nil && !result.Ran { // the result is not printed
		return fmt.Errorf("%w; %w", runErr, endErr)
	}
	if runErr != nil && endErr != nil {
		problem := endErr.Error()
		if hint := Hint(endErr); hint != "" {
			problem += "; " + hint
		}
		result.Problems = append(result.Problems, problem)
	}
	if runErr != nil {
		return runErr
	}
	return endErr
}

// installedModules are those of modules installed in db.
func (b boundEnvironment) installedModules(ctx context.Context, pg runtime.ContainerInfo, db string, modules []string) ([]string, error) {
	states, err := b.moduleStates(ctx, pg, db)
	installed := []string{}
	for _, m := range modules {
		if slices.ContainsFunc(states, func(st moduleState) bool { return st.Name == m && st.State == "installed" }) {
			installed = append(installed, m)
		}
	}
	return installed, err
}

// readBackTested reports the requested modules as the database has them,
// after a run that did not finish; none when it cannot be read.
func (b boundEnvironment) readBackTested(ctx context.Context, pg runtime.ContainerInfo, db string, modules []string) []ModuleTestReport {
	reports := []ModuleTestReport{}
	states, err := b.moduleStates(ctx, pg, db)
	if err != nil {
		return reports
	}
	for _, st := range states {
		if slices.Contains(modules, st.Name) {
			reports = append(reports, ModuleTestReport{Name: st.Name, Requested: true, State: st.State, Version: st.Version})
		}
	}
	return reports
}

// keepTested publishes the dataset of a run. One that did not finish may
// have left transient states, and the server would resume the installation.
func (s WorkspaceService) keepTested(ctx context.Context, je jobEnvironment, db string, finished bool) error {
	var err error
	if !finished {
		_, err = je.b.runSQL(ctx, je.pg, db, resetModuleStatesScript, nil)
	}
	if err == nil {
		err = s.keepThrowaway(ctx, je.b, je.pg, je.odoo, db)
	}
	if err != nil {
		return WithHint(fmt.Errorf("keeping the throwaway database %q: %w", db, err), "run odooboat db drop "+db)
	}
	return nil
}

// testExisting updates and tests modules on a named dataset, as module
// update does (ADR 0014 §3).
func (s WorkspaceService) testExisting(ctx context.Context, je jobEnvironment, modules []string, req ModuleTestRequest,
	t *tracker, result *ModuleTestResult) error {
	b, pg := je.b, je.pg
	db, err := b.moduleDatabase(ctx, pg, req.Database, req.Reporter, true)
	if err != nil {
		return err
	}
	result.Database = db
	states, err := b.moduleStates(ctx, pg, db)
	if err != nil {
		return err
	}
	states, transient := afterReset(states)
	var missing []string
	for _, m := range modules {
		if !slices.ContainsFunc(states, func(st moduleState) bool { return st.Name == m && st.State == "installed" }) {
			missing = append(missing, m)
		}
	}
	if len(missing) > 0 {
		return notInstalledError(missing, db)
	}
	desired, err := s.desiredFor(je)
	if err != nil {
		return err
	}
	job, err := je.jobFor(desired, "test", db, helperTestRequest{Protocol: helperProtocol, Database: db, Modules: modules,
		Update: modules, Tags: req.Tags})
	if err != nil {
		return err
	}
	if err := b.resetTransient(ctx, pg, db, transient, &result.Warnings); err != nil {
		return err
	}
	run := je.runStopped(ctx, desired, job, db, testSubject(modules), t,
		func(out jobOutput) (bool, error) { return applyTestReport(result, out, req.Tags) })
	result.Ran, result.URL = run.Ran, run.URL
	result.Problems = append(result.Problems, run.Problems...)
	if run.Ran {
		result.Warnings = append(result.Warnings, fmt.Sprintf("database %q was updated by the test run", db))
	}
	if run.ReadBack {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartTimeout())
		defer cancel()
		result.Modules = b.readBackTested(rctx, pg, db, modules)
	}
	return run.Err
}

// applyTestReport fills result from the helper's output and returns
// whether the helper finished, and the error the run ends with: a module
// that did not load comes before the failures it caused.
func applyTestReport(result *ModuleTestResult, out jobOutput, tags string) (bool, error) {
	var report helperTestReport
	if err := json.Unmarshal(out.Stdout, &report); err != nil || report.Protocol != helperProtocol {
		return false, noReadableResult(out)
	}
	result.OK, result.Totals, result.Error = report.OK, report.Totals, report.Error
	result.FailuresTruncated, result.MessagesTruncated = report.FailuresTruncated, report.MessagesTruncated
	result.Modules = append(result.Modules, report.Modules...)
	result.Failures = append(result.Failures, report.Failures...)
	result.Skips = append(result.Skips, report.Skips...)
	result.Messages = append(result.Messages, report.Messages...)
	result.Problems = append(result.Problems, report.Problems...)
	if report.Error == nil && len(report.Problems) == 0 {
		result.Warnings = append(result.Warnings, untestedWarnings(report, tags)...)
	}
	switch {
	case report.Error != nil:
		return !report.Unfinished, withVectorHint(
			fmt.Errorf("%w: module test failed: %s: %s", ErrModule, report.Error.Type, report.Error.Message), report.Error)
	case len(report.Problems) > 0:
		return !report.Unfinished, fmt.Errorf("%w: %s", ErrModule, strings.Join(report.Problems, "; "))
	case len(report.Failures) > 0:
		return !report.Unfinished, fmt.Errorf("%w: %s", ErrTests, describeFailures(report.Totals))
	case !report.OK:
		return !report.Unfinished, fmt.Errorf("%w: module test failed (exit %d)", ErrModule, out.ExitCode)
	case report.Totals.none(): // nothing was tested, so nothing passed
		result.OK = false
		if tags != "" {
			return !report.Unfinished, fmt.Errorf("%w: no test matched %s", ErrTests, tags)
		}
		return !report.Unfinished, fmt.Errorf("%w: no test ran", ErrTests)
	}
	return !report.Unfinished, nil
}

// untestedWarnings names the modules expected to be tested of which no test
// ran: the requested ones, or those tags names.
func untestedWarnings(report helperTestReport, tags string) []string {
	var warnings []string
	if tags == "" {
		for _, m := range report.Modules {
			if m.Requested && m.none() {
				warnings = append(warnings, "no test ran for module "+m.Name)
			}
		}
		return warnings
	}
	for _, name := range taggedModules(tags) {
		i := slices.IndexFunc(report.Modules, func(m ModuleTestReport) bool { return m.Name == name })
		if i < 0 {
			warnings = append(warnings, fmt.Sprintf(
				"no test ran for module %s, which --tags names: a run tests only the modules it installs or updates", name))
		} else if report.Modules[i].none() && !report.Totals.none() { // else "no test matched" says it
			warnings = append(warnings, "no test ran for module "+name)
		}
	}
	return warnings
}

// taggedModuleRe matches a spec of --test-tags that selects a module:
// [+][tag]/module…, but not a file path.
var taggedModuleRe = regexp.MustCompile(`(?:^|,)\s*\+?\w*/(\w+)(/?)`)

// tagParamsRe matches the parameters of a spec, which may hold commas.
var tagParamsRe = regexp.MustCompile(`\[[^\]]*\]`)

// taggedModules are the modules tags selects, without repeats.
func taggedModules(tags string) []string {
	var names []string
	tags = tagParamsRe.ReplaceAllString(tags, "")
	for _, m := range taggedModuleRe.FindAllStringSubmatch(tags, -1) {
		if m[2] == "" && !slices.Contains(names, m[1]) {
			names = append(names, m[1])
		}
	}
	return names
}

// describeFailures words the totals of a red run: "2 failed, 1 error of 43
// tests".
func describeFailures(c TestCounts) string {
	var parts []string
	if c.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", c.Failed))
	}
	if c.Errors > 0 {
		parts = append(parts, plural(c.Errors, "error"))
	}
	return strings.Join(parts, ", ") + " of " + plural(c.Run, "test")
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
