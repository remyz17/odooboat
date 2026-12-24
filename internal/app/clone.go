package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

const OperationDBClone Operation = "db clone"

// sessionPoll and sessionWait bound the wait for a quiesced database's
// sessions to end: termination is asynchronous, and TEMPLATE refuses a
// source that still has one.
var (
	sessionPoll = 100 * time.Millisecond
	sessionWait = 10 * time.Second
	// reopenTimeout bounds the reopening of the source, which runs even
	// after ctx is cancelled.
	reopenTimeout = 30 * time.Second
)

type CloneDatabaseRequest struct {
	Selector   Selector
	Source     string
	Target     string
	Neutralize bool
	Wait       WaitOptions
	Reporter   Reporter
}

type CloneDatabaseResult struct {
	Environment string `yaml:"environment" json:"environment"`
	Source      string `yaml:"source" json:"source"`
	Target      string `yaml:"target" json:"target"`
	Series      string `yaml:"series" json:"series"`
	URL         string `yaml:"url,omitempty" json:"url,omitempty"`
	// Neutralized is the state of the copy: its source may already have
	// been neutralized.
	Neutralized bool                       `yaml:"neutralized" json:"neutralized"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

const sessionsScript = `SELECT count(*) FROM pg_stat_activity WHERE datname = :'name';
`

const templateScript = `CREATE DATABASE :"target" TEMPLATE :"source" OWNER :"role";
`

const reopenScript = `ALTER DATABASE :"name" ALLOW_CONNECTIONS true;
`

type adaptReport struct {
	Protocol    int      `json:"protocol"`
	OK          bool     `json:"ok"`
	Neutralized bool     `json:"neutralized"`
	Problems    []string `json:"problems"`
}

// CloneDatabase copies a ready dataset into a hidden target, gives the
// copy its own identity, and publishes it (ADR 0012 §6, A1.1, A2.3). The
// source is reopened on every exit path odooboat controls.
func (s WorkspaceService) CloneDatabase(ctx context.Context, req CloneDatabaseRequest) (CloneDatabaseResult, error) {
	result := CloneDatabaseResult{Source: req.Source, Target: req.Target}
	if err := validDatasetName(req.Target); err != nil {
		return result, err
	}
	o, err := s.observeBinding(req.Selector)
	if err != nil {
		return result, err
	}
	if !o.bound {
		return result, WithHint(fmt.Errorf("%w: environment %q has never been started", ErrNotRunning, o.cfg.EnvironmentName),
			"run odooboat up")
	}
	tracker := newTracker(req.Reporter)
	err = s.withEnvironment(ctx, req.Selector, OperationDBClone, req.Wait, req.Reporter, func(ctx context.Context, env LockedEnvironment) error {
		result.Environment, result.Preferences = env.Name, env.Preferences
		b, err := boundFromLocked(env)
		if err != nil {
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
		result.URL = odooURL(odoo)
		result.Series, result.Neutralized, err = s.cloneDataset(ctx, b, pg, odoo, req.Source, req.Target, req.Neutralize, tracker)
		return err
	})
	return result, err
}

func (s WorkspaceService) cloneDataset(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo,
	source, target string, neutralize bool, t *tracker) (series string, neutralized bool, err error) {
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return "", false, err
	}
	if i := slices.IndexFunc(dbs, func(d databaseInfo) bool { return d.Name == target }); i >= 0 {
		return "", false, WithHint(fmt.Errorf("%w: database %q already exists", ErrConflict, target), "odooboat db list")
	}
	i := slices.IndexFunc(dbs, func(d databaseInfo) bool { return d.Name == source })
	switch {
	case i < 0:
		return "", false, WithHint(fmt.Errorf("%w: database %q does not exist", ErrDatabase, source), "odooboat db list")
	case datasetState(dbs[i]) != DatasetReady:
		return "", false, WithHint(fmt.Errorf("%w: database %q is %s; only a ready database can be cloned",
			ErrDatabase, source, datasetState(dbs[i])), "odooboat db list")
	}
	if err := b.checkSeries(ctx, source); err != nil {
		return "", false, err
	}
	series = b.cfg.OdooVersion

	parts, err := b.datasetParts(ctx, pg, odoo, target)
	if err != nil {
		return "", false, err
	}
	if !parts.none() {
		if _, err := b.dropDataset(ctx, pg, odoo, target, parts, t, ""); err != nil {
			return "", false, err
		}
	}

	run := t.start("", StepCreate, Subject{Kind: ResourceDatabase, Name: target})
	// From the first statement on the source, it is reopened on every
	// return, even when ctx is cancelled.
	var once sync.Once
	var reopenErr error
	reopen := func() error {
		once.Do(func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reopenTimeout)
			defer cancel()
			_, reopenErr = b.runSQL(rctx, pg, maintenanceDatabase, reopenScript, map[string]string{"name": source})
		})
		return reopenErr
	}
	defer func() {
		if rerr := reopen(); rerr != nil {
			err = notReopened(err, source, rerr)
		}
	}()
	created := false
	fail := func(cause error) (string, bool, error) {
		switch {
		case ctx.Err() != nil && created:
			cause = leftInPreparation("clone", target, ctx.Err())
		case ctx.Err() != nil:
			cause = ctx.Err()
		case created:
			cause = b.cleanUpCreation(ctx, pg, odoo, target, cause, t, run.id())
		}
		run.finish(ctx, cause)
		return "", false, cause
	}

	// A cancelled ctx stops waiting for a remote command, not the command
	// (ExecContainer): the statements that change data while the source is
	// closed run to their end, and ctx is checked after each, so the reopen
	// never races them and a finished TEMPLATE is always known.
	detached := context.WithoutCancel(ctx)
	err = run.phase(ctx, StepCopy, ResourceDatabase, target, func(*meter) error {
		if _, err := b.runSQL(detached, pg, maintenanceDatabase, quiesceScript, map[string]string{"name": source}); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := b.waitNoSessions(ctx, pg, source); err != nil {
			return err
		}
		if _, err := b.runSQL(detached, pg, maintenanceDatabase, templateScript,
			map[string]string{"source": source, "target": target, "role": envspec.StagingRole}); err != nil {
			return err
		}
		created = true
		return ctx.Err()
	})
	if err != nil {
		return fail(err)
	}
	hasFilestore, err := b.pathExists(ctx, odoo, filestorePath(source))
	if err != nil {
		return fail(err)
	}
	if hasFilestore {
		err := run.phase(ctx, StepCopy, ResourceFilestore, target, func(*meter) error {
			if err := b.copyPath(detached, odoo, filestorePath(source), filestorePath(target)); err != nil {
				return err
			}
			return ctx.Err()
		})
		if err != nil {
			return fail(err)
		}
	}
	if err := reopen(); err != nil {
		return fail(err)
	}
	var report adaptReport
	var log string
	err = run.phase(ctx, StepAdapt, ResourceDatabase, target, func(*meter) (err error) {
		if report, log, err = b.runAdaptHelper(ctx, odoo, target, neutralize, true); err == nil {
			neutralized, err = b.databaseNeutralized(ctx, pg, target)
		}
		return err
	})
	if err != nil {
		series, neutralized, err = fail(err)
		if log != "" && ctx.Err() == nil {
			err = fmt.Errorf("%w\nlast lines of Odoo's log:\n%s", err, log)
		}
		return series, neutralized, err
	}
	publish := t.start(run.id(), StepPublish, Subject{Kind: ResourceDatabase, Name: target})
	if _, err := b.runSQL(ctx, pg, maintenanceDatabase, publishScript,
		map[string]string{"name": target, "owner": envspec.PostgresUser}); err != nil {
		publish.finish(ctx, err)
		return fail(err)
	}
	record := datasetRecord{Schema: 1, Origin: recordOrigin{Kind: "cloned", Source: source, Time: time.Now().UTC()},
		Odooboat: s.version, Series: series}
	if report.Neutralized {
		record.Neutralized = &recordNeutralized{Time: record.Origin.Time}
	}
	if err := b.writeRecord(ctx, odoo, target, record); err != nil {
		run.finish(ctx, err)
		return series, neutralized, WithHint(fmt.Errorf("database %q was cloned, but its record could not be written: %w", target, err),
			"db list will show its provenance as unknown")
	}
	run.finishAs(OutcomeDone)
	return series, neutralized, nil
}

// notReopened adds a failed reopening of source to err, with the remedy.
func notReopened(err error, source string, rerr error) error {
	remedy := fmt.Sprintf(`odooboat psql -d postgres -- -c 'ALTER DATABASE "%s" ALLOW_CONNECTIONS true'`, source)
	if err == nil {
		return WithHint(fmt.Errorf("%w: database %q could not be reopened: %v", ErrDatabase, source, rerr), remedy)
	}
	err = fmt.Errorf("%w; database %q could not be reopened: %v", err, source, rerr)
	if Hint(err) == "" {
		err = WithHint(err, remedy)
	}
	return err
}

// waitNoSessions waits until database name has no session left.
func (b boundEnvironment) waitNoSessions(ctx context.Context, pg runtime.ContainerInfo, name string) error {
	deadline := time.Now().Add(sessionWait)
	for {
		out, err := b.runSQL(ctx, pg, maintenanceDatabase, sessionsScript, map[string]string{"name": name})
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) == "0" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: database %q still has sessions", ErrDatabase, name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sessionPoll):
		}
	}
}

// copyPath copies src to dst in container c, keeping modes and times.
func (b boundEnvironment) copyPath(ctx context.Context, c runtime.ContainerInfo, src, dst string) error {
	var errOut bytes.Buffer
	result, err := b.containers.ExecContainer(ctx, c.ID, runtime.ExecRequest{Cmd: []string{"cp", "-a", "--", src, dst}, Stderr: &errOut})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("%w: copying %s exited %d: %s", ErrDatabase, path.Base(src), result.ExitCode, strings.TrimSpace(errOut.String()))
	}
	return nil
}

// runAdaptHelper runs the helper adapt command on database name.
func (b boundEnvironment) runAdaptHelper(ctx context.Context, odoo runtime.ContainerInfo, name string, neutralize, reset bool) (adaptReport, string, error) {
	args := []string{"adapt", "--config", path.Join(envspec.RunDir, envspec.ConfFile), "--db", name}
	if neutralize {
		args = append(args, "--neutralize")
	}
	if reset {
		args = append(args, "--reset-identity")
	}
	stdout, log, exit, err := b.runHelperSession(ctx, odoo, args, nil)
	if err != nil {
		return adaptReport{}, "", err
	}
	var report adaptReport
	if json.Unmarshal(bytes.TrimSpace(stdout), &report) != nil || report.Protocol != helperProtocol {
		return adaptReport{}, "", fmt.Errorf("%w: adapting database %q failed: helper exited %d without a report: %s",
			ErrDatabase, name, exit, log)
	}
	if !report.OK || exit != 0 {
		problems := report.Problems
		if len(problems) == 0 {
			problems = []string{fmt.Sprintf("helper exited %d", exit)}
		}
		return report, log, fmt.Errorf("%w: adapting database %q failed: %s", ErrDatabase, name, strings.Join(problems, "; "))
	}
	return report, "", nil
}
