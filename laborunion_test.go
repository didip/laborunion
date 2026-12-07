package laborunion

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

const testTimeout = 5 * time.Second

func eventually(cond func() bool) bool {
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return cond()
}

func newPool[T any](t *testing.T, worker func(context.Context, []T) error) *Pool[T] {
	t.Helper()

	p, err := New(worker)
	if err != nil {
		t.Fatalf("Failed to create pool: %v", err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		p.Shutdown(ctx)
	})

	return p
}

func newIdlePool[T any](t *testing.T, worker func(context.Context, []T) error) *Pool[T] {
	t.Helper()

	p := newPool(t, worker)
	p.SetWorkers(0)

	idle := func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.live == 0
	}
	if !eventually(idle) {
		t.Fatalf("Pool never became idle")
	}

	return p
}

func countingWorker(processed *atomic.Int64) func(context.Context, []int) error {
	return func(ctx context.Context, batch []int) error {
		processed.Add(int64(len(batch)))
		return nil
	}
}

func noopWorker(ctx context.Context, batch []int) error {
	return nil
}

func Test_DefaultSettingsAreValid(t *testing.T) {
	if err := DefaultSettings().Validate(); err != nil {
		t.Fatalf("Expected default settings to be valid. Got: %v", err)
	}
}

func Test_SettingsValidate(t *testing.T) {
	invalid := map[string]func(*Settings){
		"negative workers":       func(s *Settings) { s.Workers = -1 },
		"zero queue size":        func(s *Settings) { s.QueueSize = 0 },
		"zero batch size":        func(s *Settings) { s.BatchSize = 0 },
		"negative batch linger":  func(s *Settings) { s.BatchLinger = -time.Second },
		"negative retries":       func(s *Settings) { s.Retries = -1 },
		"negative retry backoff": func(s *Settings) { s.RetryBackoff = -time.Second },
	}

	for name, change := range invalid {
		s := DefaultSettings()
		change(&s)

		if err := s.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("Expected ErrInvalid for %v. Got: %v", name, err)
		}
	}

	zeroes := DefaultSettings()
	zeroes.Workers = 0
	zeroes.BatchLinger = 0
	zeroes.Retries = 0
	zeroes.RetryBackoff = 0

	if err := zeroes.Validate(); err != nil {
		t.Errorf("Expected zero workers, linger, retries and backoff to be valid. Got: %v", err)
	}
}
