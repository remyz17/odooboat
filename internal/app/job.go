package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// ErrModule: a module operation failed; ErrModuleRefused: it was refused
// before any module changed (ADR 0013 §6, A3.2).
var (
	ErrModule        = errors.New("module operation failed")
	ErrModuleRefused = errors.New("module operation refused")
)

const (
	// jobStopGrace bounds the stop of a job: the helper installs no SIGTERM
	// handler and ends at once (ADR 0013 A1.2).
	jobStopGrace = 5 * time.Second
	// maxJobResult bounds what a job may write on stdout, its result.
	maxJobResult = 8 << 20
)

// jobOutput is what a finished job gave: its stdout, the result, and its
// exit code.
type jobOutput struct {
	Stdout   []byte
	ExitCode int
}

// errJobResultTooLarge stops following a job whose stdout exceeds
// maxJobResult.
var errJobResultTooLarge = fmt.Errorf("%w: the helper's result exceeds 8 MiB", ErrModule)

// limitedBuffer keeps up to max bytes and fails past them.
type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		return 0, errJobResultTooLarge
	}
	return b.buf.Write(p)
}

// stepWriter reports what is written as output of a step.
type stepWriter struct {
	run    *stepRun
	stream Stream
}

func (w stepWriter) Write(p []byte) (int, error) {
	w.run.output(w.stream, bytes.Clone(p))
	return len(p), nil
}

// runJob runs job to its end (ADR 0013 §3): its stderr is the output of run,
// its stdout is collected. The container is always removed; on
// cancellation it is stopped first and ctx's error is returned.
func runJob(ctx context.Context, containers runtime.ContainerStore, job envspec.Container, run *stepRun) (jobOutput, error) {
	id, err := containers.CreateContainer(ctx, job.Spec)
	if err != nil {
		return jobOutput{}, err
	}
	cleanup := context.WithoutCancel(ctx)
	finished := false
	defer func() {
		// A start cancelled on the client side may have started the job
		// on the engine: anything but a finished job is stopped first.
		if !finished {
			_ = ignoreNotFound(containers.StopContainer(cleanup, id, jobStopGrace))
		}
		_ = ignoreNotFound(containers.RemoveContainer(cleanup, id))
	}()
	if len(job.Files) > 0 {
		archive, err := envspec.Archive(job.Files)
		if err != nil {
			return jobOutput{}, err
		}
		if err := containers.CopyToContainer(ctx, id, job.Files[0].Dir, bytes.NewReader(archive)); err != nil {
			return jobOutput{}, err
		}
	}
	if err := containers.StartContainer(ctx, id); err != nil {
		return jobOutput{}, err
	}
	stdout := &limitedBuffer{max: maxJobResult}
	err = containers.ContainerLogs(ctx, id, runtime.LogOptions{Follow: true, Tail: -1}, stdout, stepWriter{run, StreamStderr})
	var info runtime.ContainerInfo
	if err == nil {
		info, err = waitExited(ctx, containers, id)
	}
	if err == nil {
		finished = true
		return jobOutput{Stdout: stdout.buf.Bytes(), ExitCode: info.ExitCode}, nil
	}
	if ctx.Err() != nil {
		return jobOutput{}, ctx.Err()
	}
	return jobOutput{}, err
}

// waitExited inspects container id until it no longer runs; the logs of a
// followed container may end just before its state changes.
func waitExited(ctx context.Context, containers runtime.ContainerStore, id string) (runtime.ContainerInfo, error) {
	for {
		info, err := containers.InspectContainer(ctx, id)
		if err != nil || info.State != runtime.ContainerRunning {
			return info, err
		}
		select {
		case <-ctx.Done():
			return info, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// leftoverJob is the job container of a run that died: under the lock, no
// other run owns it (ADR 0013 §3).
type leftoverJob struct {
	info runtime.ContainerInfo
	// database is where the job may have left transient module states;
	// empty for one the server does not serve, or an older odooboat's job.
	database string
}

// stopLeftoverJobs stops the job containers of this environment. They keep
// the name of their database until settle removes them.
func stopLeftoverJobs(ctx context.Context, containers runtime.ContainerStore, workspaceID, environmentID string) ([]leftoverJob, error) {
	listed, err := containers.ListContainers(ctx, runtime.LabelFilter{
		runtime.LabelWorkspace: workspaceID, runtime.LabelEnvironment: environmentID, runtime.LabelRole: string(runtime.RoleJob)})
	if err != nil {
		return nil, err
	}
	var jobs []leftoverJob
	for _, c := range listed {
		claim := runtime.DecodeOwnership(runtime.ResourceContainer, c.Labels)
		if claim.State != runtime.ClaimValid || claim.Ownership.WorkspaceID != workspaceID ||
			claim.Ownership.EnvironmentID != environmentID || claim.Ownership.Role != runtime.RoleJob {
			continue
		}
		if c.State == runtime.ContainerRunning {
			if err := ignoreNotFound(containers.StopContainer(ctx, c.ID, jobStopGrace)); err != nil {
				return nil, err
			}
		}
		jobs = append(jobs, leftoverJob{info: c, database: claim.Ownership.Database})
	}
	return jobs, nil
}

// settleLeftoverJobs resets the module states stopped jobs left transient,
// which the next start of odoo would act on, then removes the jobs (ADR
// 0013 A3.1). A job whose reset failed stays: only it names the database.
func (b boundEnvironment) settleLeftoverJobs(ctx context.Context, pg runtime.ContainerInfo, jobs []leftoverJob, t *tracker,
	warnings *[]string) ([]ResourceReport, error) {
	var removed []ResourceReport
	for _, job := range jobs {
		run := t.start("", StepRemove, resourceSubject(runtime.ResourceContainer, job.info.Name, runtime.RoleJob))
		err := b.resetAfterJob(ctx, pg, job.database, warnings)
		if err == nil {
			err = ignoreNotFound(b.containers.RemoveContainer(ctx, job.info.ID))
		}
		run.finish(ctx, err)
		if err != nil {
			return removed, err
		}
		removed = append(removed, ResourceReport{Kind: runtime.ResourceContainer, Role: runtime.RoleJob, Name: job.info.Name,
			Action: ActionOf(StepRemove, OutcomeDone)})
	}
	return removed, nil
}

// resetAfterJob resets the transient module states of db, unless it is
// empty, or was dropped or closed since.
func (b boundEnvironment) resetAfterJob(ctx context.Context, pg runtime.ContainerInfo, db string, warnings *[]string) error {
	if db == "" {
		return nil
	}
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(dbs, func(d databaseInfo) bool { return d.Name == db && d.AllowConnections }) {
		return nil
	}
	states, err := b.moduleStates(ctx, pg, db)
	if err != nil {
		return err
	}
	_, transient := afterReset(states)
	var reset []string
	err = b.resetTransient(ctx, pg, db, transient, &reset)
	for _, w := range reset {
		*warnings = append(*warnings, fmt.Sprintf("database %q: %s", db, w))
	}
	return err
}

// requireHelperCommand refuses an image built before the helper had
// command, before anything changes (ADR 0014 §7): argparse exits 2 on a
// command it does not know.
func (b boundEnvironment) requireHelperCommand(ctx context.Context, odoo runtime.ContainerInfo, command string) error {
	var stderr bytes.Buffer
	result, err := b.containers.ExecContainer(ctx, odoo.ID, runtime.ExecRequest{
		Cmd: []string{envspec.Entrypoint, "python", "-I", envspec.HelperPath, command, "--help"}, Stderr: &stderr})
	switch {
	case err != nil:
		return err
	case result.ExitCode == 0:
		return nil
	case result.ExitCode == 2:
		return WithHint(fmt.Errorf("%w: the image of environment %q has no %s command", ErrConflict, b.cfg.EnvironmentName, command),
			"run odooboat up to rebuild the environment image, then retry")
	}
	return fmt.Errorf("%w: the helper exited %d: %s", ErrModule, result.ExitCode, strings.TrimSpace(stderr.String()))
}

// jobEnvironment is a running environment ready for a job, under its lock.
type jobEnvironment struct {
	env      LockedEnvironment
	b        boundEnvironment
	in       lifecycleInputs
	stores   lifecycleEngine
	pg, odoo runtime.ContainerInfo
	// warnings tell what the runs that died left.
	warnings []string
}

// openJobEnvironment checks what the job of a helper command needs, then
// settles the jobs of runs that died.
func (s WorkspaceService) openJobEnvironment(ctx context.Context, env LockedEnvironment, command string, t *tracker) (jobEnvironment, error) {
	je := jobEnvironment{env: env}
	var err error
	if je.in, err = resolveLifecycle(env.Config); err != nil {
		return je, err
	}
	required := []runtime.Capability{
		runtime.CapLabelsContainer, runtime.CapLabelsFilter, runtime.CapContainerCopy, runtime.CapContainerExitStatus,
		runtime.CapLogsFollow, runtime.CapLogsFollowEnds, runtime.CapLogsSeparateStreams,
	}
	if needsBindMounts(env.Config) {
		required = append(required, runtime.CapMountBind)
	}
	if je.stores, err = lifecycleStores(env, required...); err != nil {
		return je, err
	}
	if je.b, err = boundFromLocked(env); err != nil {
		return je, err
	}
	if je.pg, err = je.b.running(ctx, runtime.RolePostgres); err != nil {
		return je, err
	}
	if je.odoo, err = je.b.running(ctx, runtime.RoleOdoo); err != nil {
		return je, err
	}
	if err = je.b.requireHelperCommand(ctx, je.odoo, command); err != nil {
		return je, err
	}
	// Last: a refusal leaves a killed job to up, which needs it.
	jobs, err := stopLeftoverJobs(ctx, je.stores.containers, env.WorkspaceID, env.Binding.ID)
	if err != nil {
		return je, err
	}
	_, err = je.b.settleLeftoverJobs(ctx, je.pg, jobs, t, &je.warnings)
	return je, err
}

// desiredFor derives what the environment's containers should be. A job
// runs what the running server runs, or nothing (ADR 0013 A2.2).
func (s WorkspaceService) desiredFor(je jobEnvironment) (envspec.Desired, error) {
	env, cfg := je.env, je.env.Config
	desired, err := envspec.New(envspec.Inputs{
		Config: cfg,
		Identity: envspec.Identity{WorkspaceID: env.WorkspaceID, EnvironmentID: env.Binding.ID, Project: cfg.ProjectName,
			Environment: env.Name, OperationID: env.OperationID, Version: s.version},
		Images:         envspec.Images{Odoo: je.odoo.ImageID, Postgres: je.pg.ImageID},
		MasterPassword: je.in.masterPassword, Configured: je.in.configured,
	})
	if err != nil {
		return envspec.Desired{}, err
	}
	if claim := runtime.DecodeOwnership(runtime.ResourceContainer, je.odoo.Labels); claim.Ownership.Spec != desired.Odoo.Hash {
		return envspec.Desired{}, WithHint(fmt.Errorf(
			"%w: the odoo container of environment %q does not run the current configuration", ErrConflict, env.Name),
			"run odooboat up to apply the configuration, then retry")
	}
	return desired, nil
}

// jobFor derives from desired the job that runs command on request; db is
// the database it works on when the server serves it, else empty.
func (je jobEnvironment) jobFor(desired envspec.Desired, command, db string, request any) (envspec.Container, error) {
	content, err := json.Marshal(request)
	if err != nil {
		return envspec.Container{}, err
	}
	return desired.Job(command, je.env.OperationID, db, content)
}

// restartTimeout bounds starting odoo again after an interruption.
var restartTimeout = func() time.Duration { return odooReadyTimeout + 30*time.Second }

// stoppedRun is what a job that ran with odoo stopped gave.
type stoppedRun struct {
	// Ran is set once the job ran, or may have. ReadBack is set when it
	// did not finish: only the database says what it did.
	Ran, ReadBack bool
	URL           string
	Problems      []string
	// Err follows ADR 0013 A4: an interruption, then the job's own error,
	// then a server that is not ready, which is a problem when it is not Err.
	Err error
}

// runStopped runs job on database db with odoo stopped, then starts odoo
// again and waits for it, whatever happened. report reads the job's output
// and returns whether the helper finished, and the error of the run.
func (je jobEnvironment) runStopped(ctx context.Context, desired envspec.Desired, job envspec.Container, db string,
	subject Subject, t *tracker, report func(jobOutput) (bool, error)) stoppedRun {
	var result stoppedRun
	containers := je.stores.containers
	odooSubject := resourceSubject(runtime.ResourceContainer, je.odoo.Name, runtime.RoleOdoo)
	stop := t.start("", StepStop, odooSubject)
	stopErr := ignoreNotFound(containers.StopContainer(ctx, je.odoo.ID, odooStopGrace))
	stop.finish(ctx, stopErr)

	var jobErr error
	finished := false
	if stopErr == nil {
		run := t.start("", StepJob, subject)
		var out jobOutput
		if out, jobErr = runJob(ctx, containers, job, run); jobErr == nil {
			result.Ran = true
			finished, jobErr = report(out)
		}
		run.finish(ctx, jobErr)
	}

	// Odoo starts again whatever happened, on a context the interruption
	// does not end (ADR 0013 §3 step 5, §8).
	interrupted := ctx.Err() != nil
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartTimeout())
	defer cancel()
	// A helper that finished caught its own failure and Odoo reset the
	// states; one that died, was stopped, ended on a sys.exit(), or could
	// not be followed may have left them transient, and the start would
	// resume its work (A1.1).
	if stopErr == nil && !finished {
		result.Ran, result.ReadBack = true, true
		if _, err := je.b.runSQL(rctx, je.pg, db, resetModuleStatesScript, nil); err != nil {
			result.Problems = append(result.Problems, "resetting transient module states: "+err.Error())
		}
	}
	start := t.start("", StepStart, odooSubject)
	readyErr := startContainer(rctx, containers, je.odoo.ID, desired.Odoo.Spec.Ports)
	if readyErr == nil {
		wait := t.start(start.id(), StepWait, odooSubject)
		readyErr = waitReady(rctx, containers, &desired.Odoo, wait)
		wait.finish(rctx, readyErr)
	}
	start.finish(rctx, readyErr)
	if info, err := containers.InspectContainer(rctx, je.odoo.ID); err == nil {
		result.URL = odooURL(info)
	}
	switch {
	case interrupted:
		result.Err = ctx.Err()
	case jobErr != nil:
		result.Err = jobErr
	case readyErr != nil:
		result.Err = readyErr
	default:
		result.Err = stopErr
	}
	if readyErr != nil && result.Err != readyErr {
		result.Problems = append(result.Problems, readyErr.Error())
	}
	return result
}
