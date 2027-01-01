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
		Spec: runtime.ContainerSpec{Name: name, Image: image, Labels: jobLabels(f.t, result.WorkspaceID, result.EnvironmentID),
			Files: []runtime.File{{Dir: envspec.RunDir, Name: envspec.RequestFile, Mode: 0o640, Content: []byte(`{}`)}}}}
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
		t.Error("the job has no request.json")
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

// A job needs its run to the end, and neither the logs nor an exit code kept
// by the engine (ADR 0005 A6.3).
func TestModuleRequiresRunAttached(t *testing.T) {
	without := func(caps ...runtime.Capability) runtime.Capabilities {
		return slices.DeleteFunc(slices.Clone(accessCapabilities), func(c runtime.Capability) bool { return slices.Contains(caps, c) })
	}
	f := newModuleFixture(t)
	f.engine.capabilities = without(runtime.CapContainerRunAttached)
	f.engine.calls = nil
	if _, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale"); !errors.Is(err, ErrRuntimeUnsupported) ||
		!strings.Contains(err.Error(), "container.run-attached") || len(f.engine.calls) != 0 {
		t.Fatalf("err = %v, calls = %v", err, f.engine.calls)
	}
	f.engine.capabilities = without(runtime.CapContainerExitStatus, runtime.CapLogsFollow, runtime.CapLogsFollowEnds, runtime.CapLogsSeparateStreams)
	if _, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale"); err != nil {
		t.Fatal(err)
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

// killedJob leaves what a killed `module update sale -d db` leaves: odoo
// stopped, the job container, and sale in a transient state.
func (f *moduleFixture) killedJob(db string) string {
	f.t.Helper()
	odoo := f.engine.containers[f.odooName()]
	odoo.State = runtime.ContainerExited
	claim := runtime.DecodeOwnership(runtime.ResourceContainer, odoo.Labels).Ownership
	name, err := runtime.JobName("demo", "default", claim.EnvironmentID, testJobOperation)
	if err != nil {
		f.t.Fatal(err)
	}
	labels := jobLabels(f.t, claim.WorkspaceID, claim.EnvironmentID)
	if db != "" {
		labels[runtime.LabelDatabase] = db
	}
	f.engine.containers[name] = &runtime.ContainerInfo{ID: "killed", Name: name, ImageID: odoo.ImageID, Labels: labels,
		State: runtime.ContainerRunning}
	f.pg.modules["sale"].state = "to upgrade"
	f.engine.calls = nil
	return name
}

// The server would resume the operation: the states are reset between the
// stop of the job and the start of odoo, on the job's database only.
func TestUpResetsTheStatesOfAKilledJob(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.dbs["other"] = odooDatabase("18.0.1.3")
	job, odoo := f.killedJob("demo"), f.odooName()
	f.pg.calls = nil
	result := f.mustUp()
	want := []string{"stop " + job, "sql reset", "remove " + job, "start " + odoo}
	if !slices.Equal(f.engine.calls, want) {
		t.Fatalf("calls = %v, want %v", f.engine.calls, want)
	}
	if f.pg.modules["sale"].state != "installed" || len(f.pg.scriptsTo("other")) != 0 {
		t.Errorf("sale is %s, scripts to other: %d", f.pg.modules["sale"].state, len(f.pg.scriptsTo("other")))
	}
	if len(result.Warnings) == 0 || !slices.ContainsFunc(result.Warnings, func(w string) bool {
		return strings.Contains(w, `database "demo"`) && strings.Contains(w, "module sale")
	}) {
		t.Errorf("warnings = %q", result.Warnings)
	}
	for _, w := range result.Warnings {
		if strings.Contains(w, job) {
			t.Errorf("the job is reported as stale: %q", w)
		}
	}
}

// The label is the only trace of the operation: an up that fails before
// the reset keeps the container, and the next one does the reset.
func TestUpKeepsAKilledJobUntilTheReset(t *testing.T) {
	f := newModuleFixture(t)
	job := f.killedJob("demo")
	f.pg.failStates = true
	if _, err := f.up(false); !errors.Is(err, ErrDatabase) {
		t.Fatalf("err = %v", err)
	}
	if c := f.engine.containers[job]; c == nil || c.State == runtime.ContainerRunning {
		t.Fatalf("job = %+v", c)
	}
	if f.engine.containers[f.odooName()].State == runtime.ContainerRunning {
		t.Error("odoo started before the reset")
	}
	f.pg.failStates = false
	f.mustUp()
	if _, ok := f.engine.containers[job]; ok || f.pg.modules["sale"].state != "installed" {
		t.Errorf("job left %v, sale is %s", ok, f.pg.modules["sale"].state)
	}
}

func TestUpAfterAKilledJobOfADroppedDatabase(t *testing.T) {
	f := newModuleFixture(t)
	job := f.killedJob("gone")
	f.mustUp()
	if _, ok := f.engine.containers[job]; ok || slices.Contains(f.engine.calls, "sql reset") {
		t.Errorf("job left %v, calls = %v", ok, f.engine.calls)
	}
}

func TestModuleOperationsLabelTheirDatabase(t *testing.T) {
	f := newModuleFixture(t)
	run := f.engine.jobRun
	var label string
	f.engine.jobRun = func(spec runtime.ContainerSpec, files map[string][]byte) (string, string, int) {
		label = spec.Labels[runtime.LabelDatabase]
		return run(spec, files)
	}
	if _, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale"); err != nil || label != "demo" {
		t.Fatalf("label = %q, err = %v", label, err)
	}
}

// Without odoo running the operation is refused, and must leave the trace
// up needs.
func TestModuleRefusedKeepsAKilledJob(t *testing.T) {
	f := newModuleFixture(t)
	job := f.killedJob("demo")
	if _, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("err = %v", err)
	}
	if _, ok := f.engine.containers[job]; !ok || len(f.engine.calls) != 0 {
		t.Errorf("calls = %v", f.engine.calls)
	}
}

func TestModuleSettlesAKilledJobOfAnotherDatabase(t *testing.T) {
	f := newModuleFixture(t)
	f.pg.dbs["other"] = odooDatabase("18.0.1.3")
	job := f.killedJob("other")
	f.engine.containers[f.odooName()].State = runtime.ContainerRunning // started by hand
	result, err := f.run(context.Background(), ModuleActionUpdate, "demo", "sale")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"stop " + job, "sql reset", "remove " + job}; !slices.Equal(f.engine.calls[:3], want) {
		t.Errorf("calls = %v", f.engine.calls)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], `database "other"`) {
		t.Errorf("warnings = %q", result.Warnings)
	}
}

func (f *moduleFixture) down() DownResult {
	f.t.Helper()
	result, err := f.service.Down(context.Background(), DownRequest{Selector: f.selector, Wait: WaitOptions{Policy: WaitFailFast}})
	if err != nil {
		f.t.Fatal(err)
	}
	return result
}

// down removes the container that names the database, so it does the reset.
func TestDownResetsTheStatesOfAKilledJob(t *testing.T) {
	f := newModuleFixture(t)
	job := f.killedJob("demo")
	result := f.down()
	stop, reset := slices.Index(f.engine.calls, "stop "+job), slices.Index(f.engine.calls, "sql reset")
	if stop < 0 || reset < stop || f.pg.modules["sale"].state != "installed" {
		t.Errorf("calls = %v", f.engine.calls)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "module sale") || len(f.engine.containers) != 0 {
		t.Errorf("warnings = %q, containers = %v", result.Warnings, f.engine.containers)
	}
}

// Without PostgreSQL the reset is impossible: down goes on and says so.
func TestDownWithoutPostgresWarnsAboutAKilledJob(t *testing.T) {
	f := newModuleFixture(t)
	f.killedJob("demo")
	for _, c := range f.engine.containers {
		if runtime.DecodeOwnership(runtime.ResourceContainer, c.Labels).Ownership.Role == runtime.RolePostgres {
			c.State = runtime.ContainerExited
		}
	}
	result := f.down()
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], `database "demo"`) || len(f.engine.containers) != 0 {
		t.Errorf("warnings = %q, containers = %v", result.Warnings, f.engine.containers)
	}
}

// After a reboot PostgreSQL is stopped too: the reset waits for it.
func TestUpResetsAfterPostgresStarts(t *testing.T) {
	f := newModuleFixture(t)
	job, odoo := f.killedJob("demo"), f.odooName()
	f.engine.containers[job].State = runtime.ContainerExited
	postgres := ""
	for name, c := range f.engine.containers {
		if runtime.DecodeOwnership(runtime.ResourceContainer, c.Labels).Ownership.Role == runtime.RolePostgres {
			postgres, c.State = name, runtime.ContainerExited
		}
	}
	f.mustUp()
	if want := []string{"start " + postgres, "sql reset", "remove " + job, "start " + odoo}; !slices.Equal(f.engine.calls, want) {
		t.Errorf("calls = %v, want %v", f.engine.calls, want)
	}
}
