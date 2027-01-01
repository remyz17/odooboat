package runtimetest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/remyz17/odooboat/internal/runtime"
)

// writerFunc is a writer made of a function.
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// testRunContainer covers what a job needs (ADR 0005 A6.3, ADR 0013 §3): a
// container runs to its end with its streams apart and its exit code known,
// and an observer that gives up does not stop it.
func testRunContainer(t *testing.T, connect Factory) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	engine := connect(ctx, t)
	defer engine.Close()
	requireCapabilities(t, engine, runtime.CapLabelsContainer, runtime.CapLabelsFilter, runtime.CapContainerRunAttached)
	f := newFixture(ctx, t, engine)

	t.Run("streams and exit code", func(t *testing.T) {
		id := f.container("run", "", nil, nil, "sh", "-c", "echo out; echo err >&2; exit 3")
		var stdout, stderr bytes.Buffer
		code, err := f.containers.RunContainer(ctx, id, &stdout, &stderr)
		if err != nil || code != 3 {
			t.Fatalf("code = %d, %v, want 3", code, err)
		}
		if stdout.String() != "out\n" || stderr.String() != "err\n" {
			t.Fatalf("stdout %q, stderr %q", stdout.String(), stderr.String())
		}
	})
	t.Run("large output", func(t *testing.T) {
		const lines = 600_000 // about 4 MiB
		var want strings.Builder
		for i := 1; i <= lines; i++ {
			want.WriteString(strconv.Itoa(i))
			want.WriteByte('\n')
		}
		id := f.container("large", "", nil, nil, "sh", "-c", "echo first >&2; seq 1 "+strconv.Itoa(lines)+"; echo last >&2")
		var stdout, stderr bytes.Buffer
		code, err := f.containers.RunContainer(ctx, id, &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("code = %d, %v, want 0", code, err)
		}
		if stdout.String() != want.String() {
			t.Errorf("stdout has %d bytes, want the %d that were written, in order", stdout.Len(), want.Len())
		}
		if stderr.String() != "first\nlast\n" {
			t.Errorf("stderr = %q", stderr.String())
		}
	})
	// Both observers below give up on the first output, which therefore
	// arrives while the container runs.
	gaveUp := func(t *testing.T, role string, run func(id string) error, want error) {
		t.Helper()
		id := f.container(role, "", nil, nil, "sh", "-c", "echo started; exec sleep 600")
		done := make(chan error, 1)
		go func() { done <- run(id) }()
		select {
		case err := <-done:
			if !errors.Is(err, want) {
				t.Fatalf("err = %v, want %v", err, want)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the run did not end")
		}
		if info, err := f.containers.InspectContainer(ctx, id); err != nil || info.State != runtime.ContainerRunning {
			t.Fatalf("container = %+v, %v, want it running", info, err)
		}
	}
	t.Run("cancelled", func(t *testing.T) {
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		gaveUp(t, "cancelled", func(id string) error {
			_, err := f.containers.RunContainer(runCtx, id, writerFunc(func(p []byte) (int, error) {
				stop()
				return len(p), nil
			}), io.Discard)
			return err
		}, context.Canceled)
	})
	t.Run("writer error", func(t *testing.T) {
		full := errors.New("no room left")
		gaveUp(t, "writer", func(id string) error {
			_, err := f.containers.RunContainer(ctx, id, writerFunc(func([]byte) (int, error) { return 0, full }), io.Discard)
			return err
		}, full)
	})
}
