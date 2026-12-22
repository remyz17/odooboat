package app

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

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
}

// moduleState is a row of ir_module_module.
type moduleState struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Version string `json:"version"`
}

// moduleStatesScript reads the requested modules and every module left in
// a transient state; psql variable modules holds the comma-joined names.
const moduleStatesScript = `SELECT coalesce(json_agg(json_build_object('name', name, 'state', state, 'version', coalesce(latest_version, '')) ORDER BY name), '[]')
FROM ir_module_module
WHERE name = ANY(string_to_array(:'modules', ',')) OR state IN ('to install', 'to upgrade', 'to remove');
`

// resetModuleStatesScript is what Odoo's reset_modules_state runs on every
// series (ADR 0013 A1.1).
const resetModuleStatesScript = `UPDATE ir_module_module SET state = 'installed'   WHERE state IN ('to remove', 'to upgrade');
UPDATE ir_module_module SET state = 'uninstalled' WHERE state = 'to install';
`

// restartTimeout bounds starting odoo again after an interruption.
var restartTimeout = func() time.Duration { return odooReadyTimeout + 30*time.Second }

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
		return nil, fmt.Errorf("%w: no module given", ErrModule)
	}
	var out []string
	for _, n := range names {
		if !ValidModuleName(n) {
			return nil, fmt.Errorf("%w: invalid module name %q: names match %s", ErrModule, n, ModuleNameRule)
		}
		if action == ModuleActionUninstall && n == "base" {
			return nil, fmt.Errorf("%w: base cannot be uninstalled", ErrModule)
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, nil
}

// runModules is the module operation shared by the three actions (ADR 0013).
func (s WorkspaceService) runModules(ctx context.Context, action ModuleAction, op Operation, req ModuleRequest) (ModuleResult, error) {
	result := ModuleResult{Action: action, Modules: []ModuleReport{}, Messages: []ModuleMessage{}, Problems: []string{}, Warnings: []string{}}
	modules, err := moduleNames(action, req.Modules)
	if err != nil {
		return result, err
	}
	// withEnvironment binds an unbound environment; a module operation
	// never does.
	o, err := s.observeBinding(req.Selector)
	if err != nil {
		return result, err
	}
	if !o.bound {
		return result, WithHint(fmt.Errorf("%w: environment %q has never been started", ErrNotRunning, o.cfg.EnvironmentName),
			"run odooboat up")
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
	cfg := env.Config
	in, err := resolveLifecycle(cfg)
	if err != nil {
		return err
	}
	required := []runtime.Capability{
		runtime.CapLabelsContainer, runtime.CapLabelsFilter, runtime.CapContainerCopy, runtime.CapContainerExitStatus,
		runtime.CapLogsFollow, runtime.CapLogsFollowEnds, runtime.CapLogsSeparateStreams,
	}
	if needsBindMounts(cfg) {
		required = append(required, runtime.CapMountBind)
	}
	stores, err := lifecycleStores(env, required...)
	if err != nil {
		return err
	}
	b, err := boundFromLocked(env)
	if err != nil {
		return err
	}
	if _, err := removeLeftoverJobs(ctx, stores.containers, env.WorkspaceID, env.Binding.ID, t); err != nil {
		return err
	}
	pg, err := b.running(ctx, runtime.RolePostgres)
	if err != nil {
		return err
	}
	odoo, err := b.running(ctx, runtime.RoleOdoo)
	if err != nil {
		return err
	}
	if err := b.requireHelperCommand(ctx, odoo, "module"); err != nil {
		return err
	}
	db, err := b.moduleDatabase(ctx, pg, req)
	if err != nil {
		return err
	}
	result.Database = db

	states, err := b.moduleStates(ctx, pg, db, modules)
	if err != nil {
		return err
	}
	if states, err = b.resetTransient(ctx, pg, db, states, result); err != nil {
		return err
	}

	// What each requested module needs; the others are unchanged.
	known := map[string]moduleState{}
	for _, st := range states {
		known[st.Name] = st
	}
	unchanged := map[string]ModuleReport{}
	var pending, notInstalled []string
	for _, m := range modules {
		st, ok := known[m]
		installed := ok && st.State == "installed"
		switch {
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
		return WithHint(fmt.Errorf("%w: %s not installed in database %q", ErrModule, describeModules(notInstalled), db),
			"odooboat module install "+strings.Join(notInstalled, " "))
	}
	if len(pending) == 0 {
		result.OK, result.URL = true, odooURL(odoo)
		result.Modules = mergeModuleReports(modules, unchanged, nil)
		return nil
	}
	confirmed := []string{}
	if action == ModuleActionUninstall {
		if confirmed, err = b.confirmUninstall(ctx, pg, db, pending, req.Confirm); err != nil {
			return err
		}
	}

	// The job runs what the stopped server runs, or nothing (plan ruling 2).
	desired, err := envspec.New(envspec.Inputs{
		Config: cfg,
		Identity: envspec.Identity{WorkspaceID: env.WorkspaceID, EnvironmentID: env.Binding.ID, Project: cfg.ProjectName,
			Environment: env.Name, OperationID: env.OperationID, Version: s.version},
		Images:         envspec.Images{Odoo: odoo.ImageID, Postgres: pg.ImageID},
		MasterPassword: in.masterPassword, Configured: in.configured,
	})
	if err != nil {
		return err
	}
	if claim := runtime.DecodeOwnership(runtime.ResourceContainer, odoo.Labels); claim.Ownership.Spec != desired.Odoo.Hash {
		return WithHint(fmt.Errorf("%w: the odoo container of environment %q does not run the current configuration",
			ErrConflict, env.Name), "run odooboat up to apply the configuration, then retry")
	}
	request, err := json.Marshal(helperModuleRequest{Protocol: helperProtocol, Action: action, Database: db,
		Modules: pending, Confirmed: confirmed})
	if err != nil {
		return err
	}
	job, err := desired.Job(env.OperationID, request)
	if err != nil {
		return err
	}

	odooSubject := resourceSubject(runtime.ResourceContainer, odoo.Name, runtime.RoleOdoo)
	stop := t.start("", StepStop, odooSubject)
	stopErr := ignoreNotFound(stores.containers.StopContainer(ctx, odoo.ID, odooStopGrace))
	stop.finish(ctx, stopErr)

	var out jobOutput
	var jobErr error
	reported := false
	if stopErr == nil {
		run := t.start("", StepJob, Subject{Kind: ResourceModules, Name: string(action) + " " + strings.Join(pending, ",")})
		out, jobErr = runJob(ctx, stores.containers, job, run)
		if jobErr == nil {
			result.Ran = true
			reported, jobErr = applyModuleReport(result, action, out, modules, unchanged)
		}
		run.finish(ctx, jobErr)
	}

	// Odoo starts again whatever happened, on a context the interruption
	// does not end (ADR 0013 §3 step 5, §8).
	interrupted := ctx.Err() != nil
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartTimeout())
	defer cancel()
	// A helper that reported caught its own failure and Odoo reset the
	// states; one that died, was stopped, or could not be followed may
	// have left them transient, and the start would resume its work
	// (A1.1).
	readBack := stopErr == nil && !reported
	if readBack {
		result.Ran = true
		if _, err := b.runSQL(rctx, pg, db, resetModuleStatesScript, nil); err != nil {
			result.Problems = append(result.Problems, "resetting transient module states: "+err.Error())
		}
	}
	start := t.start("", StepStart, odooSubject)
	readyErr := startContainer(rctx, stores.containers, odoo.ID, desired.Odoo.Spec.Ports)
	if readyErr == nil {
		wait := t.start(start.id(), StepWait, odooSubject)
		readyErr = waitReady(rctx, stores.containers, &desired.Odoo, wait)
		wait.finish(rctx, readyErr)
	}
	start.finish(rctx, readyErr)
	if info, err := stores.containers.InspectContainer(rctx, odoo.ID); err == nil {
		result.URL = odooURL(info)
	}

	if readBack {
		if after, err := b.moduleStates(rctx, pg, db, modules); err == nil {
			result.Modules = readBackReports(action, modules, known, after)
		}
	}
	if interrupted {
		if readyErr != nil {
			result.Problems = append(result.Problems, readyErr.Error())
		}
		return ctx.Err()
	}
	switch {
	case readyErr != nil:
		return readyErr
	case stopErr != nil:
		return stopErr
	}
	return jobErr
}

// moduleDatabase chooses the dataset (ADR 0012 §2) and checks it can take a
// module operation: not reserved, present, ready, and of this series.
func (b boundEnvironment) moduleDatabase(ctx context.Context, pg runtime.ContainerInfo, req ModuleRequest) (string, error) {
	db, err := b.database(ctx, req.Database, false, Session{Reporter: req.Reporter})
	if err != nil {
		return "", err
	}
	if prefix := config.ReservedDatabasePrefix(db); prefix != "" {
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
	if state := datasetState(dbs[i]); state != DatasetReady {
		return "", WithHint(fmt.Errorf("%w: database %q is %s, not ready", ErrDatabase, db, state), "odooboat db list")
	}
	return db, b.checkSeries(ctx, db)
}

// moduleStates reads the requested modules and those in a transient state.
func (b boundEnvironment) moduleStates(ctx context.Context, pg runtime.ContainerInfo, db string, modules []string) ([]moduleState, error) {
	out, err := b.runSQL(ctx, pg, db, moduleStatesScript, map[string]string{"modules": strings.Join(modules, ",")})
	if err != nil {
		return nil, err
	}
	var states []moduleState
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &states); err != nil {
		return nil, fmt.Errorf("%w: reading module states: %v", ErrDatabase, err)
	}
	return states, nil
}

// resetTransient resets the states a run that died left (ADR 0013 A1.1)
// and returns the states as the reset left them.
func (b boundEnvironment) resetTransient(ctx context.Context, pg runtime.ContainerInfo, db string, states []moduleState,
	result *ModuleResult) ([]moduleState, error) {
	var names []string
	for _, st := range states {
		if strings.HasPrefix(st.State, "to ") {
			names = append(names, st.Name)
		}
	}
	if len(names) == 0 {
		return states, nil
	}
	if _, err := b.runSQL(ctx, pg, db, resetModuleStatesScript, nil); err != nil {
		return nil, err
	}
	result.Warnings = append(result.Warnings, fmt.Sprintf("%s left in a transient state by an interrupted run and %s reset",
		describeModules(names), map[bool]string{true: "was", false: "were"}[len(names) == 1]))
	reset := slices.Clone(states)
	for i, st := range reset {
		switch st.State {
		case "to install":
			reset[i].State = "uninstalled"
		case "to upgrade", "to remove":
			reset[i].State = "installed"
		}
	}
	return reset, nil
}

// describeModules words module names: "module a" or "modules a, b".
func describeModules(names []string) string {
	if len(names) == 1 {
		return "module " + names[0]
	}
	return "modules " + strings.Join(names, ", ")
}

// applyModuleReport fills result from the helper's output and returns
// whether the helper reported, and the error the operation ends with.
func applyModuleReport(result *ModuleResult, action ModuleAction, out jobOutput, requested []string, unchanged map[string]ModuleReport) (bool, error) {
	var report helperModuleReport
	if err := json.Unmarshal(out.Stdout, &report); err != nil || report.Protocol != helperProtocol {
		return false, fmt.Errorf("%w: the helper wrote no readable result (exit %d)", ErrModule, out.ExitCode)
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
		return true, nil
	case report.Error != nil:
		return true, fmt.Errorf("%w: module %s failed: %s: %s", ErrModule, action, report.Error.Type, report.Error.Message)
	case len(report.Problems) > 0:
		return true, fmt.Errorf("%w: %s", ErrModule, strings.Join(report.Problems, "; "))
	}
	return true, fmt.Errorf("%w: module %s failed (exit %d)", ErrModule, action, out.ExitCode)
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

// readBackReports are the requested modules as read back after a job that
// was interrupted or gave no result: what the job committed stays.
func readBackReports(action ModuleAction, requested []string, before map[string]moduleState, after []moduleState) []ModuleReport {
	reports := []ModuleReport{}
	for _, name := range requested {
		b := before[name]
		var a moduleState
		if i := slices.IndexFunc(after, func(st moduleState) bool { return st.Name == name }); i >= 0 {
			a = after[i]
		}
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
		reports = append(reports, ModuleReport{Name: name, Requested: true, Before: b.State, After: a.State,
			VersionBefore: b.Version, VersionAfter: a.Version, Outcome: outcome})
	}
	return reports
}

// dependentsScript lists, transitively, the modules that depend on the
// comma-joined modules of psql variable modules and are not already being
// removed, as Odoo's downstream_dependencies does.
const dependentsScript = `WITH RECURSIVE dependents(name) AS (
  SELECT unnest(string_to_array(:'modules', ','))
  UNION
  SELECT m.name FROM ir_module_module_dependency d
  JOIN ir_module_module m ON m.id = d.module_id
  JOIN dependents ON d.name = dependents.name
  WHERE m.state NOT IN ('uninstalled', 'uninstallable', 'to remove')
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
