package app

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"testing"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// locked runs fn on the fixture's running environment, under its lock.
func (f *lifecycleFixture) locked(ctx context.Context, fn func(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo) error) error {
	f.t.Helper()
	return f.service.withEnvironment(ctx, f.selector, OperationDBCreate, WaitOptions{Policy: WaitFailFast}, nil,
		func(ctx context.Context, env LockedEnvironment) error {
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
			return fn(ctx, b, pg, odoo)
		})
}

func (p *pgFake) ran(script string) bool {
	for _, c := range p.calls {
		if c.script == script {
			return true
		}
	}
	return false
}

func TestReservedName(t *testing.T) {
	name, err := reservedName("ob-test-", nil)
	if err != nil || !regexp.MustCompile(`^ob-test-[0-9a-f]{8}$`).MatchString(name) {
		t.Fatalf("name = %q, err = %v", name, err)
	}
}

func TestCreateThrowaway(t *testing.T) {
	for _, demo := range []bool{false, true} {
		f := newLifecycle(t, newResourceEngine(t), "")
		f.mustUp()
		fake := f.databases(map[string]*fakeDatabase{})
		if err := f.locked(context.Background(), func(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo) error {
			return f.service.createThrowaway(ctx, b, pg, odoo, "ob-test-1", demo, newTracker(nil))
		}); err != nil {
			t.Fatal(err)
		}
		req := fake.createRequests[0]
		if modules, _ := json.Marshal(req["modules"]); string(modules) != `["base"]` || req["demo"] != demo {
			t.Errorf("request = %v, want base with demo %v", req, demo)
		}
		if d := fake.dbs["ob-test-1"]; d == nil || d.owner != envspec.StagingRole {
			t.Errorf("ob-test-1 = %+v, want hidden", d)
		}
		if fake.ran(publishScript) || len(fake.records) != 0 {
			t.Errorf("a hidden dataset was published or recorded: %v", fake.records)
		}
	}
}

func TestCreateThrowawayInterrupted(t *testing.T) {
	shortGrace(t)
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
	fake.helperStarted = make(chan struct{})
	f.engine.nextSession = newFakeSession(map[runtime.Signal]int{runtime.SignalTerm: 143})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-fake.helperStarted; cancel() }()
	err := f.locked(ctx, func(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo) error {
		return f.service.createThrowaway(ctx, b, pg, odoo, "ob-test-1", false, newTracker(nil))
	})
	if !errors.Is(err, context.Canceled) || Hint(err) != "" {
		t.Fatalf("err = %v, hint %q", err, Hint(err))
	}
	if fake.dbs["ob-test-1"] != nil || fake.filestores["ob-test-1"] || fake.records["ob-test-1"] || fake.dbs["demo"] == nil {
		t.Errorf("dbs = %v, filestores = %v, records = %v", fake.dbs, fake.filestores, fake.records)
	}
}

func TestKeepThrowaway(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{
		"ob-test-1": {owner: envspec.StagingRole, allowConnections: true, latestVersion: ptr("18.0.1.3")}})
	if err := f.locked(context.Background(), func(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo) error {
		return f.service.keepThrowaway(ctx, b, pg, odoo, "ob-test-1")
	}); err != nil {
		t.Fatal(err)
	}
	if owner := fake.dbs["ob-test-1"].owner; owner != envspec.PostgresUser {
		t.Errorf("owner = %q", owner)
	}
	var record datasetRecord
	if err := json.Unmarshal([]byte(fake.recordContent["ob-test-1"]), &record); err != nil {
		t.Fatal(err)
	}
	if record.Origin.Kind != "throwaway" || record.Series != "18.0" || record.Origin.Time.IsZero() {
		t.Errorf("record = %+v", record)
	}
}

func TestRemoveLeftoverThrowaways(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	staged := func() *fakeDatabase {
		return &fakeDatabase{owner: envspec.StagingRole, allowConnections: true, latestVersion: ptr("18.0.1.3")}
	}
	fake := f.databases(map[string]*fakeDatabase{"ob-test-a": staged(), "ob-test-b": odooDatabase("18.0.1.3"),
		"ob-restore-c": staged(), "demo": odooDatabase("18.0.1.3")})
	fake.filestores["ob-test-a"], fake.filestores["ob-test-b"] = true, true
	if err := f.locked(context.Background(), func(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo) error {
		return b.removeLeftoverThrowaways(ctx, pg, odoo, newTracker(nil))
	}); err != nil {
		t.Fatal(err)
	}
	if fake.dbs["ob-test-a"] != nil || fake.filestores["ob-test-a"] {
		t.Error("the leftover stayed")
	}
	if len(fake.dbs) != 3 || !fake.filestores["ob-test-b"] {
		t.Errorf("dbs = %v, filestores = %v: only ob-test-a is a leftover", fake.dbs, fake.filestores)
	}
}
