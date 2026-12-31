package app

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

const (
	OperationModuleInstall   Operation = "module install"
	OperationModuleUpdate    Operation = "module update"
	OperationModuleUninstall Operation = "module uninstall"
)

// ModuleAction is what a module operation does (ADR 0013 §1).
type ModuleAction string

const (
	ModuleActionInstall   ModuleAction = "install"
	ModuleActionUpdate    ModuleAction = "update"
	ModuleActionUninstall ModuleAction = "uninstall"
)

var moduleNameRe = regexp.MustCompile(`^[a-z0-9_]+$`)

// ModuleNameRule is the rule module names follow.
const ModuleNameRule = `^[a-z0-9_]+$`

// ValidModuleName reports whether name is a module name odooboat accepts.
func ValidModuleName(name string) bool { return moduleNameRe.MatchString(name) }

type ModuleRequest struct {
	Selector Selector
	// Database is the dataset; empty applies the selection of ADR 0012 §2.
	Database string
	Modules  []string
	Wait     WaitOptions
	// Confirm is asked once before an uninstall changes anything; nil or
	// false means not confirmed. internal/app never reads a terminal.
	Confirm  func(ctx context.Context, question string) (bool, error)
	Reporter Reporter
}

// ModuleReport is one module of a result: a requested one, or one whose
// state or version changed.
type ModuleReport struct {
	Name          string `yaml:"name" json:"name"`
	Requested     bool   `yaml:"requested" json:"requested"`
	Before        string `yaml:"before" json:"before"`
	After         string `yaml:"after" json:"after"`
	VersionBefore string `yaml:"versionBefore" json:"versionBefore"`
	VersionAfter  string `yaml:"versionAfter" json:"versionAfter"`
	// Outcome is installed, updated, uninstalled, unchanged, or failed.
	Outcome string `yaml:"outcome" json:"outcome"`
}

// ModuleMessage is a log record of level WARNING or above, merged with its
// duplicates (ADR 0013 §6).
type ModuleMessage struct {
	Level     string `yaml:"level" json:"level"`
	Logger    string `yaml:"logger" json:"logger"`
	Module    string `yaml:"module" json:"module"`
	Message   string `yaml:"message" json:"message"`
	Traceback string `yaml:"traceback" json:"traceback"`
	Count     int    `yaml:"count" json:"count"`
}

// ModuleError is the exception the action raised (ADR 0013 A1.3).
type ModuleError struct {
	Type      string `yaml:"type" json:"type"`
	Message   string `yaml:"message" json:"message"`
	Traceback string `yaml:"traceback" json:"traceback"`
}

type ModuleResult struct {
	Environment       string          `yaml:"environment" json:"environment"`
	Database          string          `yaml:"database" json:"database"`
	Action            ModuleAction    `yaml:"action" json:"action"`
	OK                bool            `yaml:"ok" json:"ok"`
	Modules           []ModuleReport  `yaml:"modules" json:"modules"`
	Messages          []ModuleMessage `yaml:"messages" json:"messages"`
	MessagesTruncated int             `yaml:"messagesTruncated" json:"messagesTruncated"`
	Error             *ModuleError    `yaml:"error,omitempty" json:"error,omitempty"`
	URL               string          `yaml:"url,omitempty" json:"url,omitempty"`
	Problems          []string        `yaml:"problems" json:"problems"`
	Warnings          []string        `yaml:"warnings" json:"warnings"`
	// Ran is true once the job ran: the result is then worth printing even
	// with an error.
	Ran         bool                       `yaml:"-" json:"-"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

// helperModuleRequest is the request of the helper's module command.
type helperModuleRequest struct {
	Protocol  int          `json:"protocol"`
	Action    ModuleAction `json:"action"`
	Database  string       `json:"database"`
	Modules   []string     `json:"modules"`
	Confirmed []string     `json:"confirmed"`
}

// helperModuleReport is the result of the helper's module command.
type helperModuleReport struct {
	Protocol int  `json:"protocol"`
	OK       bool `json:"ok"`
	Modules  []struct {
		Name          string `json:"name"`
		Requested     bool   `json:"requested"`
		Before        string `json:"before"`
		After         string `json:"after"`
		VersionBefore string `json:"version_before"`
		VersionAfter  string `json:"version_after"`
		Outcome       string `json:"outcome"`
	} `json:"modules"`
	Messages          []ModuleMessage `json:"messages"`
	MessagesTruncated int             `json:"messages_truncated"`
	Error             *ModuleError    `json:"error"`
	Problems          []string        `json:"problems"`
	// Unfinished: the action was cut short, by sys.exit() for instance,
	// and Odoo may not have reset the states of the modules.
	Unfinished bool `json:"unfinished"`
}

// moduleState is a row of ir_module_module.
type moduleState struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Version string `json:"version"`
}

// moduleStatesScript reads every module, so that two readings tell what a
// run changed.
const moduleStatesScript = `SELECT coalesce(json_agg(json_build_object('name', name, 'state', state, 'version', coalesce(latest_version, '')) ORDER BY name), '[]')
FROM ir_module_module;
`

// resetModuleStatesScript is what Odoo's reset_modules_state runs on every
// series (ADR 0013 A1.1).
const resetModuleStatesScript = `UPDATE ir_module_module SET state = 'installed'   WHERE state IN ('to remove', 'to upgrade');
UPDATE ir_module_module SET state = 'uninstalled' WHERE state = 'to install';
`

func (s WorkspaceService) ModuleInstall(ctx context.Context, req ModuleRequest) (ModuleResult, error) {
	return s.runModules(ctx, ModuleActionInstall, OperationModuleInstall, req)
}

func (s WorkspaceService) ModuleUninstall(ctx context.Context, req ModuleRequest) (ModuleResult, error) {
	return s.runModules(ctx, ModuleActionUninstall, OperationModuleUninstall, req)
}

func (s WorkspaceService) ModuleUpdate(ctx context.Context, req ModuleRequest) (ModuleResult, error) {
	return s.runModules(ctx, ModuleActionUpdate, OperationModuleUpdate, req)
}

// moduleNames validates the requested names and drops repeats, keeping
// their order.
func moduleNames(action ModuleAction, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: no module given", ErrModuleRefused)
	}
	var out []string
	for _, n := range names {
		if !ValidModuleName(n) {
			return nil, fmt.Errorf("%w: invalid module name %q: names match %s", ErrModuleRefused, n, ModuleNameRule)
		}
		if action == ModuleActionUninstall && n == "base" {
			return nil, fmt.Errorf("%w: base cannot be uninstalled", ErrModuleRefused)
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, nil
}

// requireStarted refuses an environment that was never started:
// withEnvironment would bind it, and a module operation never does.
func (s WorkspaceService) requireStarted(sel Selector) error {
	o, err := s.observeBinding(sel)
	if err != nil {
		return err
	}
	if !o.bound {
		return WithHint(fmt.Errorf("%w: environment %q has never been started", ErrNotRunning, o.cfg.EnvironmentName),
			"run odooboat up")
	}
	return nil
}

// notInstalledError refuses modules that must be installed in db.
func notInstalledError(names []string, db string) error {
	return WithHint(fmt.Errorf("%w: %s not installed in database %q", ErrModuleRefused, describeModules(names), db),
		"odooboat module install "+strings.Join(names, " "))
}

// noReadableResult is the error of a helper that died.
func noReadableResult(out jobOutput) error {
	return fmt.Errorf("%w: the helper wrote no readable result (exit %d)", ErrModule, out.ExitCode)
}

// runModules is the module operation shared by the three actions (ADR 0013).
func (s WorkspaceService) runModules(ctx context.Context, action ModuleAction, op Operation, req ModuleRequest) (ModuleResult, error) {
	result := ModuleResult{Action: action, Modules: []ModuleReport{}, Messages: []ModuleMessage{}, Problems: []string{}, Warnings: []string{}}
	modules, err := moduleNames(action, req.Modules)
	if err != nil {
		return result, err
	}
	if err := s.requireStarted(req.Selector); err != nil {
		return result, err
	}
	tracker := newTracker(req.Reporter)
	err = s.withEnvironment(ctx, req.Selector, op, req.Wait, req.Reporter, func(ctx context.Context, env LockedEnvironment) error {
		result.Environment, result.Preferences = env.Name, env.Preferences
		return s.modules(ctx, env, action, modules, req, tracker, &result)
	})
	return result, err
}

func (s WorkspaceService) modules(ctx context.Context, env LockedEnvironment, action ModuleAction, modules []string,
	req ModuleRequest, t *tracker, result *ModuleResult) error {
	je, err := s.openJobEnvironment(ctx, env, "module", t)
	result.Warnings = append(result.Warnings, je.warnings...)
	if err != nil {
		return err
	}
	b, pg, odoo := je.b, je.pg, je.odoo
	db, err := b.moduleDatabase(ctx, pg, req.Database, req.Reporter, false)
	if err != nil {
		return err
	}
	result.Database = db

	states, err := b.moduleStates(ctx, pg, db)
	if err != nil {
		return err
	}
	states, transient := afterReset(states)

	// What each requested module needs; the others are unchanged.
	known := map[string]moduleState{}
	for _, st := range states {
		known[st.Name] = st
	}
	unchanged := map[string]ModuleReport{}
	var pending, notInstalled, unknown []string
	for _, m := range modules {
		st, ok := known[m]
		installed := ok && st.State == "installed"
		switch {
		case action == ModuleActionUninstall && !ok:
			unknown = append(unknown, m)
		case action == ModuleActionUpdate && !installed:
			notInstalled = append(notInstalled, m)
		case action == ModuleActionInstall && installed, action == ModuleActionUninstall && !installed:
			unchanged[m] = ModuleReport{Name: m, Requested: true, Before: st.State, After: st.State,
				VersionBefore: st.Version, VersionAfter: st.Version, Outcome: "unchanged"}
		default:
			pending = append(pending, m)
		}
	}
	if len(notInstalled) > 0 {
		return notInstalledError(notInstalled, db)
	}
	if len(unknown) > 0 {
		return fmt.Errorf("%w: %s unknown in database %q", ErrModuleRefused, describeModules(unknown), db)
	}
	if len(pending) == 0 {
		if err := b.resetTransient(ctx, pg, db, transient, &result.Warnings); err != nil {
			return err
		}
		result.OK, result.URL = true, odooURL(odoo)
		result.Modules = mergeModuleReports(modules, unchanged, nil)
		return nil
	}
	desired, err := s.desiredFor(je)
	if err != nil {
		return err
	}
	confirmed := []string{}
	if action == ModuleActionUninstall {
		if confirmed, err = b.confirmUninstall(ctx, pg, db, pending, req.Confirm); err != nil {
			return err
		}
	}
	job, err := je.jobFor(desired, "module", db, helperModuleRequest{Protocol: helperProtocol, Action: action, Database: db,
		Modules: pending, Confirmed: confirmed})
	if err != nil {
		return err
	}
	// Last: a refused operation changes nothing.
	if err := b.resetTransient(ctx, pg, db, transient, &result.Warnings); err != nil {
		return err
	}
	run := je.runStopped(ctx, desired, job, db, Subject{Kind: ResourceModules, Name: string(action) + " " + strings.Join(pending, ",")}, t,
		func(out jobOutput) (bool, error) { return applyModuleReport(result, action, out, modules, unchanged) })
	result.Ran, result.URL = run.Ran, run.URL
	result.Problems = append(result.Problems, run.Problems...)
	if run.ReadBack {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartTimeout())
		defer cancel()
		if after, err := b.moduleStates(rctx, pg, db); err == nil {
			result.Modules = readBackReports(action, modules, known, after)
		}
	}
	return run.Err
}

// moduleDatabase chooses the dataset (ADR 0012 §2) and checks it can take a
// module operation: not reserved, present, ready, and of this series. With
// throwaway, a kept ob-test- dataset is accepted too (ADR 0014 §3).
func (b boundEnvironment) moduleDatabase(ctx context.Context, pg runtime.ContainerInfo, name string, reporter Reporter,
	throwaway bool) (string, error) {
	db, err := b.database(ctx, name, false, Session{Reporter: reporter})
	if err != nil {
		return "", err
	}
	want := DatasetReady
	if throwaway && strings.HasPrefix(db, throwawayPrefix) {
		want = DatasetThrowaway
	} else if prefix := config.ReservedDatabasePrefix(db); prefix != "" {
		return "", fmt.Errorf("%w: %q starts with the reserved prefix %q", ErrDatabase, db, prefix)
	}
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(dbs, func(d databaseInfo) bool { return d.Name == db })
	if i < 0 {
		return "", WithHint(fmt.Errorf("%w: environment %q has no database %q", ErrDatabase, b.cfg.EnvironmentName, db),
			"odooboat db list")
	}
	if state := datasetState(dbs[i]); state != want || dbs[i].Owner == envspec.StagingRole {
		return "", WithHint(fmt.Errorf("%w: database %q is %s, not ready", ErrDatabase, db, state), "odooboat db list")
	}
	return db, b.checkSeries(ctx, db)
}

// moduleStates reads the modules of db, by name.
func (b boundEnvironment) moduleStates(ctx context.Context, pg runtime.ContainerInfo, db string) ([]moduleState, error) {
	out, err := b.runSQL(ctx, pg, db, moduleStatesScript, nil)
	if err != nil {
		return nil, err
	}
	var states []moduleState
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &states); err != nil {
		return nil, fmt.Errorf("%w: reading module states: %v", ErrDatabase, err)
	}
	return states, nil
}

// afterReset are states as resetTransient leaves them, and the modules it
// would reset: an operation is checked on them before anything changes.
func afterReset(states []moduleState) (reset []moduleState, transient []string) {
	reset = slices.Clone(states)
	for i, st := range reset {
		switch st.State {
		case "to install":
			reset[i].State = "uninstalled"
		case "to upgrade", "to remove":
			reset[i].State = "installed"
		default:
			continue
		}
		transient = append(transient, st.Name)
	}
	return reset, transient
}

// resetTransient resets the states a run that died left (ADR 0013 A1.1);
// transient are the modules concerned, and nothing is done without any.
func (b boundEnvironment) resetTransient(ctx context.Context, pg runtime.ContainerInfo, db string, transient []string,
	warnings *[]string) error {
	if len(transient) == 0 {
		return nil
	}
	if _, err := b.runSQL(ctx, pg, db, resetModuleStatesScript, nil); err != nil {
		return err
	}
	*warnings = append(*warnings, fmt.Sprintf("%s left in a transient state by an interrupted run and %s reset",
		describeModules(transient), map[bool]string{true: "was", false: "were"}[len(transient) == 1]))
	return nil
}

// describeModules words module names: "module a" or "modules a, b".
func describeModules(names []string) string {
	if len(names) == 1 {
		return "module " + names[0]
	}
	return "modules " + strings.Join(names, ", ")
}

// applyModuleReport fills result from the helper's output and returns
// whether the helper finished, and the error the operation ends with.
func applyModuleReport(result *ModuleResult, action ModuleAction, out jobOutput, requested []string, unchanged map[string]ModuleReport) (bool, error) {
	var report helperModuleReport
	if err := json.Unmarshal(out.Stdout, &report); err != nil || report.Protocol != helperProtocol {
		return false, noReadableResult(out)
	}
	var reports []ModuleReport
	for _, m := range report.Modules {
		reports = append(reports, ModuleReport{Name: m.Name, Requested: m.Requested, Before: m.Before, After: m.After,
			VersionBefore: m.VersionBefore, VersionAfter: m.VersionAfter, Outcome: m.Outcome})
	}
	result.Modules = mergeModuleReports(requested, unchanged, reports)
	if report.Messages != nil {
		result.Messages = report.Messages
	}
	result.MessagesTruncated, result.Error, result.OK = report.MessagesTruncated, report.Error, report.OK
	result.Problems = append(result.Problems, report.Problems...)
	switch {
	case report.OK:
		return !report.Unfinished, nil
	case report.Error != nil:
		return !report.Unfinished, withVectorHint(
			fmt.Errorf("%w: module %s failed: %s: %s", ErrModule, action, report.Error.Type, report.Error.Message), report.Error)
	case len(report.Problems) > 0: // the helper's own checks, before any change
		return !report.Unfinished, fmt.Errorf("%w: %s", ErrModuleRefused, strings.Join(report.Problems, "; "))
	}
	return !report.Unfinished, fmt.Errorf("%w: module %s failed (exit %d)", ErrModule, action, out.ExitCode)
}

// withVectorHint says how to get the extension vector when the error that
// report describes is that it is missing (ADR 0016 §3): PostgreSQL refuses to
// create it, or a module of Odoo Enterprise says that it needs it.
func withVectorHint(err error, report *ModuleError) error {
	if !strings.Contains(report.Message, `extension "vector"`) && !strings.Contains(report.Message, "extension 'vector'") {
		return err
	}
	return WithHint(err, `add "vector" to postgresExtensions and run odooboat up; a database made before that gets it from odooboat db export, then odooboat db restore --replace --no-neutralize --keep-identity`)
}

// mergeModuleReports lists the requested modules in request order, from
// the helper's reports or as unchanged, then the helper's other reports.
func mergeModuleReports(requested []string, unchanged map[string]ModuleReport, reports []ModuleReport) []ModuleReport {
	merged := []ModuleReport{}
	for _, name := range requested {
		if i := slices.IndexFunc(reports, func(r ModuleReport) bool { return r.Name == name }); i >= 0 {
			merged = append(merged, reports[i])
		} else if r, ok := unchanged[name]; ok {
			merged = append(merged, r)
		}
	}
	for _, r := range reports {
		if !slices.Contains(requested, r.Name) {
			merged = append(merged, r)
		}
	}
	return merged
}

// readBackReports are the requested modules, then the others that changed,
// as read back after a job that was interrupted or gave no result: what the
// job committed stays.
func readBackReports(action ModuleAction, requested []string, before map[string]moduleState, after []moduleState) []ModuleReport {
	reports := []ModuleReport{}
	report := func(name string, a moduleState) ModuleReport {
		b := before[name]
		outcome := "failed"
		switch {
		case b.State != "installed" && a.State == "installed":
			outcome = "installed"
		case b.State == "installed" && a.State == "uninstalled":
			outcome = "uninstalled"
		case b.State == "installed" && a.State == "installed" && b.Version != a.Version:
			outcome = "updated"
		case action == ModuleActionInstall && b.State == "installed", action == ModuleActionUninstall && b.State != "installed":
			outcome = "unchanged"
		}
		return ModuleReport{Name: name, Requested: slices.Contains(requested, name), Before: b.State, After: a.State,
			VersionBefore: b.Version, VersionAfter: a.Version, Outcome: outcome}
	}
	for _, name := range requested {
		var a moduleState
		if i := slices.IndexFunc(after, func(st moduleState) bool { return st.Name == name }); i >= 0 {
			a = after[i]
		}
		reports = append(reports, report(name, a))
	}
	for _, a := range after {
		// The others are listed for a change, not for having been added to
		// the list of modules.
		if r := report(a.Name, a); !r.Requested && slices.Contains([]string{"installed", "updated", "uninstalled"}, r.Outcome) {
			reports = append(reports, r)
		}
	}
	return reports
}

// dependentsScript lists, transitively, the modules that depend on the
// comma-joined modules of psql variable modules, as Odoo's
// downstream_dependencies does once the transient states are reset.
const dependentsScript = `WITH RECURSIVE dependents(name) AS (
  SELECT unnest(string_to_array(:'modules', ','))
  UNION
  SELECT m.name FROM ir_module_module_dependency d
  JOIN ir_module_module m ON m.id = d.module_id
  JOIN dependents ON d.name = dependents.name
  WHERE m.state NOT IN ('uninstalled', 'uninstallable', 'to install')
)
SELECT coalesce(json_agg(name ORDER BY name), '[]') FROM dependents
WHERE name <> ALL(string_to_array(:'modules', ','));
`

// confirmUninstall lists the dependents an uninstall of modules removes
// too, asks once, and returns the confirmed set (ADR 0013 §4).
func (b boundEnvironment) confirmUninstall(ctx context.Context, pg runtime.ContainerInfo, db string, modules []string,
	confirm func(context.Context, string) (bool, error)) ([]string, error) {
	out, err := b.runSQL(ctx, pg, db, dependentsScript, map[string]string{"modules": strings.Join(modules, ",")})
	if err != nil {
		return nil, err
	}
	var dependents []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &dependents); err != nil {
		return nil, fmt.Errorf("%w: reading dependent modules: %v", ErrDatabase, err)
	}
	question := "Uninstall " + strings.Join(modules, ", ")
	if len(dependents) > 0 {
		question += " and their dependents " + strings.Join(dependents, ", ")
	}
	question += "? Their data is deleted."
	if confirm == nil {
		return nil, fmt.Errorf("%w: uninstalling %s needs a confirmation", ErrNotConfirmed, strings.Join(modules, ", "))
	}
	ok, err := confirm(ctx, question)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: nothing was uninstalled", ErrNotConfirmed)
	}
	return append(slices.Clone(modules), dependents...), nil
}
