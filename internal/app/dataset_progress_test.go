package app

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/remyz17/odooboat/internal/runtime"
)

var restoreName = regexp.MustCompile(`ob-restore-[0-9a-f]+`)

// outline words the steps in start order, indented under their parent, with
// their outcome.
func outline(events []Event) []string {
	depth := map[string]int{}
	var out []string
	for _, s := range started(events) {
		if s.Parent != "" {
			depth[s.ID] = depth[s.Parent] + 1
		}
		f, _ := finished(events, s.ID)
		line := strings.Repeat("  ", depth[s.ID]) + string(s.Kind) + " " + string(s.Subject.Kind) + " " + s.Subject.Name + ": " + string(f.Outcome)
		out = append(out, restoreName.ReplaceAllString(line, "TMP"))
	}
	return out
}

// lastTransfer returns the last Transfer of the step of this kind and
// resource.
func lastTransfer(events []Event, kind StepKind, resource ResourceKind) (last Transfer, ok bool) {
	for _, s := range started(events) {
		if s.Kind != kind || s.Subject.Kind != resource {
			continue
		}
		for _, e := range events {
			if tr, is := e.(Transfer); is && tr.ID == s.ID {
				last, ok = tr, true
			}
		}
	}
	return last, ok
}

func assertOutline(t *testing.T, events []Event, want ...string) {
	t.Helper()
	assertBalanced(t, events)
	if got := outline(events); !slices.Equal(got, want) {
		t.Errorf("steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func progressFixture(t *testing.T) (*lifecycleFixture, *pgFake) {
	t.Helper()
	shortSessionWait(t)
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
	fake.filestores["demo"] = true
	return f, fake
}

func TestRestoreReportsPhases(t *testing.T) {
	yes := func(context.Context, string) (bool, error) { return true, nil }
	zip := odooZipFile(t, "18.0", map[string]string{"aa/x": "12345", "bb/y": "678"})
	for name, tc := range map[string]struct {
		req  RestoreDatabaseRequest
		want []string
	}{
		"zip": {RestoreDatabaseRequest{Name: "copy", File: zip}, []string{
			"create database copy: done",
			"  load database copy: done",
			"  load filestore copy: done",
			"  adapt database copy: done",
			"  publish database copy: done"}},
		"dump alone, unchanged": {RestoreDatabaseRequest{Name: "copy", File: customDump(t, 15), NoNeutralize: true, KeepIdentity: true}, []string{
			"create database copy: done",
			"  load database copy: done",
			"  publish database copy: done"}},
		"replace": {RestoreDatabaseRequest{Name: "demo", File: zip, Replace: true, Confirm: yes}, []string{
			"create database demo: done",
			"  load database demo: done",
			"  load filestore demo: done",
			"  adapt database demo: done",
			"  publish database demo: done",
			"    remove database demo: done",
			"    remove filestore demo: done"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := progressFixture(t)
			var r recorder
			tc.req.Reporter = &r
			if _, err := f.restore(context.Background(), tc.req); err != nil {
				t.Fatal(err)
			}
			assertOutline(t, r.all(), tc.want...)
			if name != "zip" {
				return
			}
			if got, _ := lastTransfer(r.all(), StepLoad, ResourceDatabase); got.Current != int64(len(testDump)) || got.Total != got.Current {
				t.Errorf("database transfer = %+v, want %d bytes of as many", got, len(testDump))
			}
			if got, _ := lastTransfer(r.all(), StepLoad, ResourceFilestore); got.Current != 8 || got.Total != 8 {
				t.Errorf("filestore transfer = %+v, want 8 bytes of 8", got)
			}
		})
	}
}

// The phase that stopped says so, and what is removed after a failure
// belongs to the restore.
func TestRestoreReportsWherePhasesStop(t *testing.T) {
	shortGrace(t)
	file := odooZipFile(t, "18.0", map[string]string{"aa/x": "1"})
	load := []string{"psql", "-X"}

	f, _ := progressFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.hold(load, map[runtime.Signal]int{runtime.SignalTerm: 143}, cancel)
	var r recorder
	if _, err := f.restore(ctx, RestoreDatabaseRequest{Name: "copy", File: file, Reporter: &r}); err == nil {
		t.Fatal("restore succeeded")
	}
	assertOutline(t, r.all(), "create database copy: interrupted", "  load database copy: interrupted")

	f, _ = progressFixture(t)
	f.hold(load, nil, func() {}).exit(3)
	r = recorder{}
	if _, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "copy", File: file, Reporter: &r}); err == nil {
		t.Fatal("restore succeeded")
	}
	assertOutline(t, r.all(), "create database copy: failed", "  load database copy: failed", "  remove database TMP: done")
}

func TestCloneReportsPhases(t *testing.T) {
	f, fake := progressFixture(t)
	clone := func(r Reporter) error {
		_, err := f.service.CloneDatabase(context.Background(), CloneDatabaseRequest{Selector: f.selector, Source: "demo", Target: "copy",
			Neutralize: true, Wait: WaitOptions{Policy: WaitFailFast}, Reporter: r})
		return err
	}
	var r recorder
	if err := clone(&r); err != nil {
		t.Fatal(err)
	}
	assertOutline(t, r.all(),
		"create database copy: done",
		"  copy database copy: done",
		"  copy filestore copy: done",
		"  adapt database copy: done",
		"  publish database copy: done")

	delete(fake.dbs, "copy")
	delete(fake.filestores, "copy")
	delete(fake.records, "copy")
	fake.adaptProblems = []string{"boom"}
	r = recorder{}
	if err := clone(&r); err == nil {
		t.Fatal("clone succeeded")
	}
	assertOutline(t, r.all(),
		"create database copy: failed",
		"  copy database copy: done",
		"  copy filestore copy: done",
		"  adapt database copy: failed",
		"  remove database copy: done",
		"  remove filestore copy: done")
}

func TestExportReportsPhases(t *testing.T) {
	shortGrace(t)
	f, _ := progressFixture(t)
	export := func(ctx context.Context, r Reporter) error {
		_, err := f.service.ExportDatabase(ctx, ExportDatabaseRequest{Selector: f.selector, Name: "demo",
			File: filepath.Join(t.TempDir(), "demo.zip"), Reporter: r})
		return err
	}
	var r recorder
	if err := export(context.Background(), &r); err != nil {
		t.Fatal(err)
	}
	assertOutline(t, r.all(), "export database demo: done", "  dump database demo: done", "  copy filestore demo: done")
	for _, step := range []struct {
		kind     StepKind
		resource ResourceKind
	}{{StepDump, ResourceDatabase}, {StepCopy, ResourceFilestore}} {
		if got, _ := lastTransfer(r.all(), step.kind, step.resource); got.Current == 0 || got.Total != 0 {
			t.Errorf("%s transfer = %+v, want bytes and no total", step.kind, got)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.hold([]string{"tar"}, map[runtime.Signal]int{runtime.SignalTerm: 143}, cancel)
	r = recorder{}
	if err := export(ctx, &r); err == nil {
		t.Fatal("export succeeded")
	}
	assertOutline(t, r.all(), "export database demo: interrupted", "  dump database demo: done", "  copy filestore demo: interrupted")
}

// A copy of gigabytes is reported a few times a second, and its last bytes
// always are.
func TestMeterLimitsReports(t *testing.T) {
	var r recorder
	tr := newTracker(&r)
	run := tr.start("", StepLoad, Subject{Kind: ResourceDatabase, Name: "demo"})
	began := time.Now()
	err := run.phase(context.Background(), StepLoad, ResourceDatabase, "demo", func(m *meter) error {
		m.expect(5000)
		for range 1000 {
			if n, err := m.Write([]byte("12345")); n != 5 || err != nil {
				t.Fatalf("write = %d, %v", n, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	run.finish(context.Background(), nil)
	reports := 0
	for _, e := range r.all() {
		if _, ok := e.(Transfer); ok {
			reports++
		}
	}
	if limit := 2 + int(time.Since(began)/transferInterval); reports > limit {
		t.Errorf("%d reports, want at most %d", reports, limit)
	}
	if got, _ := lastTransfer(r.all(), StepLoad, ResourceDatabase); got.Current != 5000 || got.Total != 5000 {
		t.Errorf("last transfer = %+v", got)
	}

	// A file that announces less than it holds has no known total.
	r = recorder{}
	run = tr.start("", StepLoad, Subject{Kind: ResourceDatabase, Name: "demo"})
	run.phase(context.Background(), StepLoad, ResourceDatabase, "demo", func(m *meter) error {
		m.expect(2)
		m.Write([]byte("12345"))
		return nil
	})
	if got, _ := lastTransfer(r.all(), StepLoad, ResourceDatabase); got.Current != 5 || got.Total != 0 {
		t.Errorf("transfer = %+v, want 5 bytes and no total", got)
	}
}
