package app

import (
	"context"
	"slices"
	"testing"

	"github.com/remyz17/odooboat/internal/runtime"
)

func TestShellCommand(t *testing.T) {
	want := []string{"odoo", "shell", "--config", "/opt/odooboat/run/odoo.conf", "--no-http", "-d", "db", "--log-level=warn"}
	if got := shellCommand("db", []string{"--log-level=warn"}); !slices.Equal(got, want) {
		t.Fatalf("shellCommand = %q", got)
	}
}

func TestPsqlCommand(t *testing.T) {
	want := []string{"psql", "-U", "odoo", "-v", "ON_ERROR_STOP=1", "-d", "dbname='db'", "-c", "select 1"}
	if got := psqlCommand("db", []string{"-c", "select 1"}); !slices.Equal(got, want) {
		t.Fatalf("psqlCommand = %q", got)
	}
}

func (f *lifecycleFixture) shell(db string) ([]Event, error) {
	var r recorder
	_, err := f.service.Shell(context.Background(), ShellRequest{Selector: f.selector, Database: db, Session: Session{Reporter: &r}})
	return r.all(), err
}

func (f *lifecycleFixture) psql(db string) ([]Event, error) {
	var r recorder
	_, err := f.service.Psql(context.Background(), PsqlRequest{Selector: f.selector, Database: db, Session: Session{Reporter: &r}})
	return r.all(), err
}

func (f *lifecycleFixture) lastSession() sessionCall {
	f.t.Helper()
	if len(f.engine.sessionCalls) == 0 {
		f.t.Fatal("no session started")
	}
	return f.engine.sessionCalls[len(f.engine.sessionCalls)-1]
}

func TestShellRunsInOdooAsImageUser(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	first := f.mustUp()
	f.databases(map[string]*fakeDatabase{"db": odooDatabase("18.0.1.3")})
	if _, err := f.shell("db"); err != nil {
		t.Fatal(err)
	}
	call := f.lastSession()
	if call.containerID != f.engine.containers[f.name(first, runtime.RoleOdoo)].ID || call.req.User != "" {
		t.Fatalf("shell session = %+v", call)
	}
}

func TestPsqlRunsInPostgresAsPostgres(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	first := f.mustUp()
	if _, err := f.psql("db"); err != nil {
		t.Fatal(err)
	}
	call := f.lastSession()
	if call.containerID != f.engine.containers[f.name(first, runtime.RolePostgres)].ID || call.req.User != "postgres" {
		t.Fatalf("psql session = %+v", call)
	}
}
