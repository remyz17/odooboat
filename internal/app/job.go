package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// ErrModule: a module operation was refused or failed (ADR 0013 §6).
var ErrModule = errors.New("module operation failed")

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

// removeLeftoverJobs removes the job containers of this environment: under
// the lock, any found is a leftover of a run that died (ADR 0013 §3).
func removeLeftoverJobs(ctx context.Context, containers runtime.ContainerStore, workspaceID, environmentID string, t *tracker) ([]ResourceReport, error) {
	listed, err := containers.ListContainers(ctx, runtime.LabelFilter{
		runtime.LabelWorkspace: workspaceID, runtime.LabelEnvironment: environmentID, runtime.LabelRole: string(runtime.RoleJob)})
	if err != nil {
		return nil, err
	}
	var removed []ResourceReport
	for _, c := range listed {
		claim := runtime.DecodeOwnership(runtime.ResourceContainer, c.Labels)
		if claim.State != runtime.ClaimValid || claim.Ownership.WorkspaceID != workspaceID ||
			claim.Ownership.EnvironmentID != environmentID || claim.Ownership.Role != runtime.RoleJob {
			continue
		}
		run := t.start("", StepRemove, resourceSubject(runtime.ResourceContainer, c.Name, runtime.RoleJob))
		err := error(nil)
		if c.State == runtime.ContainerRunning {
			err = ignoreNotFound(containers.StopContainer(ctx, c.ID, jobStopGrace))
		}
		if err == nil {
			err = ignoreNotFound(containers.RemoveContainer(ctx, c.ID))
		}
		run.finish(ctx, err)
		if err != nil {
			return removed, err
		}
		removed = append(removed, ResourceReport{Kind: runtime.ResourceContainer, Role: runtime.RoleJob, Name: c.Name,
			Action: ActionOf(StepRemove, OutcomeDone)})
	}
	return removed, nil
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
