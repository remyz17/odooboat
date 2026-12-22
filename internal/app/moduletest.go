package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/remyz17/odooboat/internal/config"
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
	Mode     string   `json:"mode"` // install or update
	Tags     string   `json:"tags"`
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
}

// ModuleTest runs the tests of modules (ADR 0014): on a throwaway dataset
// next to the running server, or on req.Database with odoo stopped.
func (s WorkspaceService) ModuleTest(ctx context.Context, req ModuleTestRequest) (ModuleTestResult, error) {
	result := ModuleTestResult{Modules: []ModuleTestReport{}, Failures: []TestFailure{}, Skips: []TestSkip{},
		Messages: []ModuleMessage{}, Problems: []string{}, Warnings: []string{}}
	if req.Database != "" && (req.Keep || req.Demo) {
		return result, fmt.Errorf("%w: keep and demo apply to a throwaway database, not to %q", ErrModule, req.Database)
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
	_, job, err := s.jobFor(je, "test", helperTestRequest{Protocol: helperProtocol, Database: db, Modules: modules,
		Mode: "install", Tags: req.Tags})
	if err != nil {
		return err
	}
	if err := s.createThrowaway(ctx, b, pg, odoo, db, req.Demo, t); err != nil {
		return err
	}
	result.Database, result.Throwaway, result.Ran = db, true, true

	run := t.start("", StepJob, testSubject(modules))
	reported := false
	out, runErr := runJob(ctx, je.stores.containers, job, run)
	if runErr == nil {
		reported, runErr = applyTestReport(result, out, req.Tags)
	}
	run.finish(ctx, runErr)

	var endErr error
	if req.Keep && ctx.Err() == nil {
		if endErr = s.keepTested(ctx, je, db, reported); endErr == nil {
			result.Kept, result.URL = true, odooURL(odoo)
		}
	}
	if ctx.Err() != nil || !req.Keep { // an interrupted dataset is of no use
		endErr = b.dropThrowaway(ctx, pg, odoo, db, t)
	}
	if ctx.Err() != nil {
		runErr = ctx.Err()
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

// keepTested publishes the dataset of a run. Without a report, transient
// states may be left, and the server would resume the installation.
func (s WorkspaceService) keepTested(ctx context.Context, je jobEnvironment, db string, reported bool) error {
	var err error
	if !reported {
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
	states, err := b.moduleStates(ctx, pg, db, modules)
	if err != nil {
		return err
	}
	if states, err = b.resetTransient(ctx, pg, db, states, &result.Warnings); err != nil {
		return err
	}
	var missing []string
	for _, m := range modules {
		if !slices.ContainsFunc(states, func(st moduleState) bool { return st.Name == m && st.State == "installed" }) {
			missing = append(missing, m)
		}
	}
	if len(missing) > 0 {
		return notInstalledError(missing, db)
	}
	desired, job, err := s.jobFor(je, "test", helperTestRequest{Protocol: helperProtocol, Database: db, Modules: modules,
		Mode: "update", Tags: req.Tags})
	if err != nil {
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
		if after, err := b.moduleStates(rctx, pg, db, modules); err == nil {
			for _, st := range after {
				if slices.Contains(modules, st.Name) {
					result.Modules = append(result.Modules, ModuleTestReport{Name: st.Name, Requested: true, State: st.State, Version: st.Version})
				}
			}
		}
	}
	return run.Err
}

// applyTestReport fills result from the helper's output and returns
// whether the helper reported, and the error the run ends with: a module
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
	switch {
	case report.Error != nil:
		return true, fmt.Errorf("%w: module test failed: %s: %s", ErrModule, report.Error.Type, report.Error.Message)
	case len(report.Problems) > 0:
		return true, fmt.Errorf("%w: %s", ErrModule, strings.Join(report.Problems, "; "))
	case len(report.Failures) > 0:
		return true, fmt.Errorf("%w: %s", ErrTests, describeFailures(report.Totals))
	case !report.OK:
		return true, fmt.Errorf("%w: module test failed (exit %d)", ErrModule, out.ExitCode)
	case tags != "" && report.Totals.none():
		result.OK = false
		return true, fmt.Errorf("%w: no test matched %s", ErrTests, tags)
	}
	if tags == "" {
		for _, m := range report.Modules {
			if m.Requested && m.none() {
				result.Warnings = append(result.Warnings, "no test ran for module "+m.Name)
			}
		}
	}
	return true, nil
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
