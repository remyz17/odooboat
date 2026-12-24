package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

func (f *lifecycleFixture) clone(ctx context.Context, source, target string, neutralize bool) (CloneDatabaseResult, error) {
	return f.service.CloneDatabase(ctx, CloneDatabaseRequest{Selector: f.selector, Source: source, Target: target,
		Neutralize: neutralize, Wait: WaitOptions{Policy: WaitFailFast}})
}

func shortSessionWait(t *testing.T) {
	t.Helper()
	sessionPoll, sessionWait = time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { sessionPoll, sessionWait = 100*time.Millisecond, 10*time.Second })
}

// sent lists what reached postgres, as "<first word of the script> <name vars>".
func (p *pgFake) sent() []string {
	var out []string
	for _, c := range p.calls {
		switch {
		case strings.Contains(c.script, "ALLOW_CONNECTIONS false"):
			out = append(out, "quiesce "+c.vars["name"])
		case strings.Contains(c.script, "count(*) FROM pg_stat_activity"):
			out = append(out, "sessions "+c.vars["name"])
		case strings.Contains(c.script, "TEMPLATE"):
			out = append(out, "template "+c.vars["source"]+">"+c.vars["target"])
		case strings.Contains(c.script, "ALLOW_CONNECTIONS true"):
			out = append(out, "reopen "+c.vars["name"])
		case strings.Contains(c.script, "OWNER TO"):
			out = append(out, "publish "+c.vars["name"])
		}
	}
	return out
}

func cloneSource() map[string]*fakeDatabase {
	return map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")}
}

func TestCloneDatabase(t *testing.T) {
	shortSessionWait(t)
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()

	t.Run("clones hidden, reopens, then publishes", func(t *testing.T) {
		fake := f.databases(cloneSource())
		fake.filestores["demo"] = true
		result, err := f.clone(context.Background(), "demo", "copy", false)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"quiesce demo", "sessions demo", "template demo>copy", "reopen demo", "publish copy"}
		if got := fake.sent(); !slices.Equal(got, want) {
			t.Errorf("sent = %q, want %q", got, want)
		}
		if !slices.Equal(fake.adaptRequests, []adaptCall{{db: "copy", reset: true}}) {
			t.Errorf("adapt = %+v", fake.adaptRequests)
		}
		if !fake.filestores["copy"] || fake.dbs["copy"].owner != envspec.PostgresUser || !fake.dbs["demo"].allowConnections {
			t.Errorf("filestore %v, owner %q, source open %v", fake.filestores["copy"], fake.dbs["copy"].owner, fake.dbs["demo"].allowConnections)
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(fake.recordContent["copy"]), &record); err != nil {
			t.Fatal(err)
		}
		origin, _ := record["origin"].(map[string]any)
		if origin["kind"] != "cloned" || origin["source"] != "demo" || record["neutralized"] != nil {
			t.Errorf("record = %v", record)
		}
		if result.Source != "demo" || result.Target != "copy" || result.Series != "18.0" || result.Neutralized {
			t.Errorf("result = %+v", result)
		}
	})

	t.Run("of a neutralized source", func(t *testing.T) {
		dbs := cloneSource()
		dbs["demo"].neutralized = true
		fake := f.databases(dbs)
		result, err := f.clone(context.Background(), "demo", "copy", false)
		if err != nil {
			t.Fatal(err)
		}
		var record map[string]any
		json.Unmarshal([]byte(fake.recordContent["copy"]), &record)
		if !result.Neutralized || fake.adaptRequests[0].neutralize || record["neutralized"] != nil {
			t.Errorf("result %+v, adapt %+v, record %v: want the copy neutralized, though not by this clone", result, fake.adaptRequests, record)
		}
	})

	t.Run("neutralize", func(t *testing.T) {
		fake := f.databases(cloneSource())
		result, err := f.clone(context.Background(), "demo", "copy", true)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(fake.adaptRequests, []adaptCall{{db: "copy", neutralize: true, reset: true}}) || !result.Neutralized {
			t.Errorf("adapt = %+v, result %+v", fake.adaptRequests, result)
		}
		var record struct {
			Neutralized *struct{ Time time.Time } `json:"neutralized"`
		}
		if json.Unmarshal([]byte(fake.recordContent["copy"]), &record) != nil || record.Neutralized == nil || record.Neutralized.Time.IsZero() {
			t.Errorf("record = %s", fake.recordContent["copy"])
		}
	})

	t.Run("existing target is a conflict", func(t *testing.T) {
		for state, db := range map[string]*fakeDatabase{
			"ready": odooDatabase("18.0.1.3"), "preparing": {owner: envspec.StagingRole, allowConnections: true}, "closed": {owner: envspec.PostgresUser},
		} {
			dbs := cloneSource()
			dbs["copy"] = db
			fake := f.databases(dbs)
			if _, err := f.clone(context.Background(), "demo", "copy", false); !errors.Is(err, ErrConflict) {
				t.Errorf("%s: err = %v", state, err)
			}
			if len(fake.sent()) != 0 {
				t.Errorf("%s: sent %q", state, fake.sent())
			}
		}
	})

	t.Run("source missing or not ready", func(t *testing.T) {
		for state, db := range map[string]*fakeDatabase{
			"absent": nil, "preparing": {owner: envspec.StagingRole, allowConnections: true}, "closed": {owner: envspec.PostgresUser},
		} {
			dbs := map[string]*fakeDatabase{}
			if db != nil {
				dbs["demo"] = db
			}
			fake := f.databases(dbs)
			_, err := f.clone(context.Background(), "demo", "copy", false)
			if !errors.Is(err, ErrDatabase) || Hint(err) != "odooboat db list" {
				t.Errorf("%s: err = %v (hint %q)", state, err, Hint(err))
			}
			if len(fake.sent()) != 0 {
				t.Errorf("%s: sent %q", state, fake.sent())
			}
		}
	})

	t.Run("source of another series", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("17.0.1.3")})
		if _, err := f.clone(context.Background(), "demo", "copy", false); !errors.Is(err, ErrIncompatibleData) {
			t.Fatalf("err = %v", err)
		}
		if len(fake.sent()) != 0 {
			t.Errorf("sent %q", fake.sent())
		}
	})

	t.Run("no filestore, no copy", func(t *testing.T) {
		f.databases(cloneSource())
		calls := len(f.engine.execCalls)
		if _, err := f.clone(context.Background(), "demo", "copy", false); err != nil {
			t.Fatal(err)
		}
		for _, c := range f.engine.execCalls[calls:] {
			if c.req.Cmd[0] == "cp" {
				t.Fatalf("copied a missing filestore: %q", c.req.Cmd)
			}
		}
	})

	t.Run("sessions end after polls", func(t *testing.T) {
		fake := f.databases(cloneSource())
		fake.sessions["demo"] = 3
		if _, err := f.clone(context.Background(), "demo", "copy", false); err != nil {
			t.Fatal(err)
		}
		if fake.sessionPolls < 4 {
			t.Errorf("polls = %d", fake.sessionPolls)
		}
	})

	t.Run("stuck sessions", func(t *testing.T) {
		fake := f.databases(cloneSource())
		fake.sessions["demo"], fake.stuckSessions = 1, true
		_, err := f.clone(context.Background(), "demo", "copy", false)
		if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), `database "demo" still has sessions`) {
			t.Fatalf("err = %v", err)
		}
		if fake.dbs["copy"] != nil || !fake.dbs["demo"].allowConnections {
			t.Errorf("copy %v, source open %v", fake.dbs["copy"], fake.dbs["demo"].allowConnections)
		}
	})

	t.Run("adapt problems drop the target", func(t *testing.T) {
		fake := f.databases(cloneSource())
		fake.filestores["demo"] = true
		fake.adaptProblems = []string{"database.uuid did not change"}
		_, err := f.clone(context.Background(), "demo", "copy", false)
		if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "database.uuid did not change") ||
			!strings.Contains(err.Error(), "the partial database was removed") {
			t.Fatalf("err = %v", err)
		}
		if fake.dbs["copy"] != nil || fake.filestores["copy"] || !fake.dbs["demo"].allowConnections {
			t.Errorf("copy %v filestore %v, source open %v", fake.dbs["copy"], fake.filestores["copy"], fake.dbs["demo"].allowConnections)
		}
	})

	t.Run("copy failure drops the target", func(t *testing.T) {
		fake := f.databases(cloneSource())
		fake.filestores["demo"] = true
		fake.failOn = "cp "
		if _, err := f.clone(context.Background(), "demo", "copy", false); !errors.Is(err, ErrDatabase) {
			t.Fatalf("err = %v", err)
		}
		if fake.dbs["copy"] != nil || !fake.dbs["demo"].allowConnections {
			t.Errorf("copy %v, source open %v", fake.dbs["copy"], fake.dbs["demo"].allowConnections)
		}
	})

	t.Run("invalid target name", func(t *testing.T) {
		for _, name := range []string{"ob-test-x", "-x"} {
			fake := f.databases(cloneSource())
			if _, err := f.clone(context.Background(), "demo", name, false); !errors.Is(err, ErrDatabase) {
				t.Errorf("%s: err = %v", name, err)
			}
			if len(fake.calls) != 0 {
				t.Errorf("%s: commands ran", name)
			}
		}
	})
}

func TestCloneDatabaseInterrupted(t *testing.T) {
	shortGrace(t)
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(cloneSource())
	fake.adaptStarted = make(chan struct{})
	f.engine.nextSession = newFakeSession(map[runtime.Signal]int{runtime.SignalTerm: 143})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := f.clone(ctx, "demo", "copy", false)
		done <- err
	}()
	<-fake.adaptStarted
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) || Hint(err) != "run odooboat db drop copy to remove it" {
		t.Fatalf("err = %v (hint %q)", err, Hint(err))
	}
	if !fake.dbs["demo"].allowConnections {
		t.Error("source left closed")
	}
	if d := fake.dbs["copy"]; d == nil || d.owner != envspec.StagingRole {
		t.Errorf("copy = %+v", d)
	}
	for _, s := range fake.order() {
		if strings.Contains(s, "DROP DATABASE") {
			t.Error("the target was dropped")
		}
	}
}

func TestCloneDatabaseReopensOnCancelDuringWait(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(cloneSource())
	fake.sessions["demo"], fake.stuckSessions = 1, true
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := f.clone(ctx, "demo", "copy", false)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if !fake.dbs["demo"].allowConnections || fake.dbs["copy"] != nil {
		t.Errorf("source open %v, copy %v", fake.dbs["demo"].allowConnections, fake.dbs["copy"])
	}
}

// Ctrl-C while TEMPLATE runs: the statement completes in the server, so
// the copy exists hidden; the source must still be reopened.
func TestCloneDatabaseCancelDuringTemplate(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(cloneSource())
	ctx, cancel := context.WithCancel(context.Background())
	fake.onScript = func(script string) {
		if strings.Contains(script, "TEMPLATE") {
			cancel()
		}
	}
	_, err := f.clone(ctx, "demo", "copy", false)
	if !errors.Is(err, context.Canceled) || Hint(err) != "run odooboat db drop copy to remove it" {
		t.Fatalf("err = %v (hint %q)", err, Hint(err))
	}
	if !fake.dbs["demo"].allowConnections {
		t.Error("source left closed")
	}
	if d := fake.dbs["copy"]; d == nil || d.owner != envspec.StagingRole {
		t.Errorf("copy = %+v", d)
	}
}

// Ctrl-C while the quiesce runs: the reopen must come after it.
func TestCloneDatabaseCancelDuringQuiesce(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(cloneSource())
	ctx, cancel := context.WithCancel(context.Background())
	fake.onScript = func(script string) {
		if strings.Contains(script, "ALLOW_CONNECTIONS false") {
			cancel()
		}
	}
	if _, err := f.clone(ctx, "demo", "copy", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if !fake.dbs["demo"].allowConnections || fake.dbs["copy"] != nil {
		t.Errorf("source open %v, copy %v", fake.dbs["demo"].allowConnections, fake.dbs["copy"])
	}
}
