package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/remyz17/odooboat/internal/runtime"
)

// sessionStore is the engine's way to run commands that can be signalled.
func (b boundEnvironment) sessionStore() (runtime.SessionStore, error) {
	store, ok := b.engine.(runtime.SessionStore)
	if !ok {
		return nil, fmt.Errorf("%w: runtime connection %q cannot run commands in containers",
			ErrRuntimeUnsupported, b.binding.Connection.Alias)
	}
	return store, nil
}

// runRemote runs in container c a command that may last, and returns its
// exit code. ExecContainer only stops waiting for its command; this one
// stops it, when ctx is cancelled or when its output cannot be written
// (ADR 0010 §7).
func (b boundEnvironment) runRemote(ctx context.Context, c runtime.ContainerInfo, req runtime.ExecRequest) (int, error) {
	store, err := b.sessionStore()
	if err != nil {
		return 0, err
	}
	running, stop := context.WithCancel(ctx)
	defer stop()
	s := Session{Stdin: req.Stdin, Stderr: req.Stderr}
	out := &stoppingWriter{w: req.Stdout, stop: stop}
	if req.Stdout != nil {
		s.Stdout = out
	}
	result, err := runSession(running, store, c.ID, req, s)
	if werr := out.failure(); werr != nil && ctx.Err() == nil {
		if errors.Is(err, ErrTerminationUnconfirmed) {
			return 0, fmt.Errorf("%w: %w", ErrTerminationUnconfirmed, werr)
		}
		return 0, fmt.Errorf("%w: %w", ErrDatabase, werr)
	}
	if err == nil {
		// The command may have ended just as ctx was cancelled.
		err = ctx.Err()
	}
	return result.ExitCode, err
}

// stoppingWriter calls stop at the first error of w, then discards: the
// command's output is still read until it ends.
type stoppingWriter struct {
	w    io.Writer
	stop func()
	mu   sync.Mutex
	err  error
}

func (s *stoppingWriter) Write(p []byte) (int, error) {
	if s.failure() == nil {
		if _, err := s.w.Write(p); err != nil {
			s.mu.Lock()
			s.err = err
			s.mu.Unlock()
			s.stop()
		}
	}
	return len(p), nil
}

func (s *stoppingWriter) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
