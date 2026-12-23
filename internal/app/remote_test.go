package app

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/remyz17/odooboat/internal/runtime"
)

// hold makes the remote command starting with prefix run until a signal of
// exitOn, and calls started once it runs.
func (f *lifecycleFixture) hold(prefix []string, exitOn map[runtime.Signal]int, started func()) *fakeSession {
	session := newFakeSession(exitOn)
	f.engine.sessionFor = func(req runtime.ExecRequest) *fakeSession {
		if len(req.Cmd) < len(prefix) || !slices.Equal(req.Cmd[:len(prefix)], prefix) {
			return nil
		}
		started()
		return session
	}
	return session
}

// Closing the connection to a remote command does not stop it: an
// interrupted export or restore must.
func TestInterruptionStopsRemoteCommand(t *testing.T) {
	shortGrace(t)
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	export := func(ctx context.Context, t *testing.T) error {
		_, err := f.export(ctx, "demo", filepath.Join(t.TempDir(), "demo.zip"), false)
		return err
	}
	restore := func(file string) func(context.Context, *testing.T) error {
		return func(ctx context.Context, t *testing.T) error {
			_, err := f.restore(ctx, RestoreDatabaseRequest{Name: "copy", File: file})
			return err
		}
	}
	zip := odooZipFile(t, "18.0", map[string]string{"aa/x": "1"})
	for name, tc := range map[string]struct {
		cmd []string
		run func(context.Context, *testing.T) error
	}{
		"export, pg_dump":     {[]string{"pg_dump"}, export},
		"export, tar":         {[]string{"tar"}, export},
		"restore, psql":       {[]string{"psql", "-X"}, restore(zip)},
		"restore, pg_restore": {[]string{"pg_restore", "-U"}, restore(customDump(t, 15))},
		"restore, filestore":  {[]string{"sh", "-c", filestoreExtractScript}, restore(zip)},
	} {
		t.Run(name, func(t *testing.T) {
			fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
			fake.filestores["demo"] = true
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			session := f.hold(tc.cmd, map[runtime.Signal]int{runtime.SignalTerm: 143}, cancel)
			err := tc.run(ctx, t)
			signals, _, closed := session.recorded()
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTerminationUnconfirmed) || !slices.Equal(signals, []runtime.Signal{runtime.SignalTerm}) || !closed {
				t.Fatalf("err = %v, signals %v, closed %v", err, signals, closed)
			}

			ctx, cancel = context.WithCancel(context.Background())
			defer cancel()
			f.hold(tc.cmd, nil, cancel)
			if err := tc.run(ctx, t); !errors.Is(err, ErrTerminationUnconfirmed) || !errors.Is(err, context.Canceled) {
				t.Fatalf("a command that does not stop: err = %v", err)
			}
		})
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// When its output has nowhere to go, as on a full disk, the command is
// stopped, and the error is the writer's.
func TestRunRemoteStopsWhenOutputFails(t *testing.T) {
	shortGrace(t)
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	b, release, err := f.service.connectBound(context.Background(), f.selector)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	pg, err := b.running(context.Background(), runtime.RolePostgres)
	if err != nil {
		t.Fatal(err)
	}
	full := errors.New("no space left on device")
	session := newFakeSession(map[runtime.Signal]int{runtime.SignalTerm: 143})
	f.engine.sessionFor = func(req runtime.ExecRequest) *fakeSession {
		if n, err := io.WriteString(req.Stdout, "rows"); n != 4 || err != nil {
			t.Errorf("the output stopped being read: %d, %v", n, err)
		}
		return session
	}
	_, err = b.runRemote(context.Background(), pg, runtime.ExecRequest{Cmd: []string{"pg_dump"}, Stdout: failingWriter{full}})
	if signals, _, _ := session.recorded(); !errors.Is(err, full) || !errors.Is(err, ErrDatabase) || !slices.Equal(signals, []runtime.Signal{runtime.SignalTerm}) {
		t.Fatalf("err = %v, signals %v", err, signals)
	}
	if strings.Contains(err.Error(), "canceled") {
		t.Errorf("err = %v, want only the writer's", err)
	}
}
