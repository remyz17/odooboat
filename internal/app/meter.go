package app

import (
	"context"
	"sync"
	"time"
)

// transferInterval is how often a meter reports at most: a sink such as
// JSON progress writes every report it receives.
const transferInterval = 200 * time.Millisecond

// meter counts the bytes written to it and reports them as the byte
// progress of a step.
type meter struct {
	run *stepRun

	mu             sync.Mutex
	current, total int64
	reported       int64
	at             time.Time
}

// expect says how many bytes will come; without it the total is unknown.
func (m *meter) expect(total int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.total = total
}

func (m *meter) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.current += int64(len(p))
	if time.Since(m.at) >= transferInterval {
		m.report()
	}
	return len(p), nil
}

// flush reports the bytes counted since the last report.
func (m *meter) flush() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current != m.reported {
		m.report()
	}
}

func (m *meter) report() {
	total := m.total
	if total < m.current {
		total = 0 // the source announced less than it holds
	}
	m.run.transfer(m.current, total)
	m.reported, m.at = m.current, time.Now()
}

// phase runs do as a step under s, on one part of dataset name. do may
// write to the meter what it transfers.
func (s *stepRun) phase(ctx context.Context, kind StepKind, resource ResourceKind, name string, do func(*meter) error) error {
	p := s.t.start(s.id(), kind, Subject{Kind: resource, Name: name})
	m := &meter{run: p}
	err := do(m)
	m.flush()
	p.finish(ctx, err)
	return err
}
