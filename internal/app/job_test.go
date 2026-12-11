package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

const testJobOperation = "6f1c2d3e-4444-4444-8444-444444444444"

// jobLabels are valid ownership labels of a job container of environment
// environmentID.
func jobLabels(t *testing.T, workspaceID, environmentID string) map[string]string {
	t.Helper()
	labels, err := runtime.Ownership{Scope: runtime.ScopeEnvironment, WorkspaceID: workspaceID, EnvironmentID: environmentID,
		Role: runtime.RoleJob, OperationID: testJobOperation, Spec: "sha256:" + strings.Repeat("c", 64),
		DisplayProject: "demo", DisplayEnvironment: "default", CreatedBy: "odooboat/test"}.Labels(runtime.ResourceContainer)
	if err != nil {
		t.Fatal(err)
	}
	return labels
}

// testJob is a job container of the fixture's environment, on the image of
// its odoo container.
func (f *lifecycleFixture) testJob(result UpResult) envspec.Container {
	f.t.Helper()
	name, err := runtime.JobName("demo", "default", result.EnvironmentID, testJobOperation)
	if err != nil {
		f.t.Fatal(err)
	}
	image := f.engine.containers[f.name(result, runtime.RoleOdoo)].ImageID
	return envspec.Container{Role: runtime.RoleJob,
		Spec:  runtime.ContainerSpec{Name: name, Image: image, Labels: jobLabels(f.t, result.WorkspaceID, result.EnvironmentID)},
		Files: []envspec.File{{Dir: envspec.RunDir, Name: envspec.RequestFile, Mode: 0o640, Content: []byte(`{}`)}}}
}

func stepOutputs(events []Event, stream Stream) string {
	var b strings.Builder
	for _, e := range events {
		if o, ok := e.(StepOutput); ok && o.Stream == stream {
			b.Write(o.Data)
		}
	}
	return b.String()
}

func TestRunJob(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	result := f.mustUp()
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) {
		return `{"ok":true}`, "line1\nline2\n", 1
	}
	job := f.testJob(result)
	r := &recorder{}
	tr := newTracker(r)
	run := tr.start("", StepJob, Subject{Kind: ResourceModules, Name: "update sale"})
	f.engine.calls = nil
	out, err := runJob(context.Background(), f.engine, job, run)
	if err != nil {
		t.Fatal(err)
	}
	if string(out.Stdout) != `{"ok":true}` || out.ExitCode != 1 {
		t.Errorf("out = %q, %d", out.Stdout, out.ExitCode)
	}
	if got := stepOutputs(r.all(), StreamStderr); got != "line1\nline2\n" {
		t.Errorf("stderr output = %q", got)
	}
	if last := f.engine.calls[len(f.engine.calls)-1]; last != "remove "+job.Spec.Name {
		t.Errorf("calls = %v", f.engine.calls)
	}
	copied := false
	for _, files := range f.engine.copied {
		if _, ok := files[envspec.RunDir+"/"+envspec.RequestFile]; ok {
			copied = true
		}
	}
	if !copied {
		t.Error("request.json was not copied")
	}
	if _, ok := f.engine.containers[job.Spec.Name]; ok {
		t.Error("job container left")
	}
}

func TestRunJobInterrupted(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	result := f.mustUp()
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) { return "", "", 0 }
	f.engine.jobBlock = make(chan struct{})
	job := f.testJob(result)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	f.engine.calls = nil
	_, err := runJob(ctx, f.engine, job, newTracker(nil).start("", StepJob, Subject{}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	stop, remove := slices.Index(f.engine.calls, "stop "+job.Spec.Name), slices.Index(f.engine.calls, "remove "+job.Spec.Name)
	if stop < 0 || remove < stop {
		t.Errorf("calls = %v", f.engine.calls)
	}
	if _, ok := f.engine.containers[job.Spec.Name]; ok {
		t.Error("job container left")
	}
}

func TestRunJobResultTooLarge(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	result := f.mustUp()
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) {
		return strings.Repeat("x", maxJobResult+1), "", 0
	}
	job := f.testJob(result)
	_, err := runJob(context.Background(), f.engine, job, newTracker(nil).start("", StepJob, Subject{}))
	if !errors.Is(err, ErrModule) || !strings.Contains(err.Error(), "8 MiB") {
		t.Fatalf("err = %v", err)
	}
	if _, ok := f.engine.containers[job.Spec.Name]; ok {
		t.Error("job container left")
	}
}

func TestUpRemovesLeftoverJob(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	result := f.mustUp()
	job := f.testJob(result)
	f.engine.containers[job.Spec.Name] = &runtime.ContainerInfo{ID: "j1", Name: job.Spec.Name, ImageID: job.Spec.Image,
		Labels: job.Spec.Labels, State: runtime.ContainerRunning}
	other := "ob-demo-default-job-99999999-6f1c2d3e"
	f.engine.containers[other] = &runtime.ContainerInfo{ID: "j2", Name: other,
		Labels: jobLabels(t, result.WorkspaceID, "99999999-9999-4999-8999-999999999999"), State: runtime.ContainerRunning}

	second := f.mustUp()
	removed := false
	for _, r := range second.Resources {
		if r.Name == job.Spec.Name && r.Action == ActionRemoved && r.Role == runtime.RoleJob {
			removed = true
		}
	}
	if !removed {
		t.Errorf("resources = %+v", second.Resources)
	}
	for _, w := range second.Warnings {
		if strings.Contains(w, job.Spec.Name) {
			t.Errorf("warning about the removed job: %s", w)
		}
	}
	if _, ok := f.engine.containers[job.Spec.Name]; ok {
		t.Error("leftover job not removed")
	}
	if _, ok := f.engine.containers[other]; !ok {
		t.Error("another environment's job was removed")
	}
}

func TestRunJobStartFailsStopsTheJob(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	result := f.mustUp()
	f.engine.jobRun = func(runtime.ContainerSpec, map[string][]byte) (string, string, int) { return "", "", 0 }
	f.engine.failures = map[string]error{"start": errors.New("start cancelled after the daemon started it")}
	job := f.testJob(result)
	f.engine.calls = nil
	if _, err := runJob(context.Background(), f.engine, job, newTracker(nil).start("", StepJob, Subject{})); err == nil {
		t.Fatal("no error")
	}
	stop, remove := slices.Index(f.engine.calls, "stop "+job.Spec.Name), slices.Index(f.engine.calls, "remove "+job.Spec.Name)
	if stop < 0 || remove < stop {
		t.Errorf("calls = %v", f.engine.calls)
	}
}
