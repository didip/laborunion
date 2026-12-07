package laborunion

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func eventually(cond func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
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
	synctest.Wait()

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

func Test_BackoffBoundDoublesUpToMax(t *testing.T) {
	s := DefaultSettings()
	s.RetryBackoff = 10 * time.Millisecond
	s.RetryBackoffMax = 50 * time.Millisecond

	want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 40 * time.Millisecond}
	for attempt, bound := range want {
		if got := backoffBound(s, attempt); got != bound {
			t.Errorf("Expected a bound of %v before retry %v. Got: %v", bound, attempt+1, got)
		}
	}

	s.RetryBackoffMax = 0
	if got := backoffBound(s, 5); got != 10*time.Millisecond {
		t.Errorf("Expected the bound to stay at 10ms without a max. Got: %v", got)
	}
}

func Test_PermanentKeepsTheError(t *testing.T) {
	cause := errors.New("bad input")
	err := Permanent(cause)

	if !errors.Is(err, ErrPermanent) || !errors.Is(err, cause) {
		t.Errorf("Expected the error to match both ErrPermanent and its cause")
	}
	if err.Error() != "bad input" {
		t.Errorf("Expected the message to stay bad input. Got: %v", err.Error())
	}
	if Permanent(nil) != nil {
		t.Errorf("Expected Permanent(nil) to be nil")
	}
}

func Test_SettingsValidate(t *testing.T) {
	invalid := map[string]func(*Settings){
		"negative workers":       func(s *Settings) { s.Workers = -1 },
		"zero queue size":        func(s *Settings) { s.QueueSize = 0 },
		"zero batch size":        func(s *Settings) { s.BatchSize = 0 },
		"negative batch linger":  func(s *Settings) { s.BatchLinger = -time.Second },
		"negative batch timeout": func(s *Settings) { s.BatchTimeout = -time.Second },
		"negative retries":       func(s *Settings) { s.Retries = -1 },
		"negative retry backoff": func(s *Settings) { s.RetryBackoff = -time.Second },
		"negative backoff max":   func(s *Settings) { s.RetryBackoffMax = -time.Second },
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
	zeroes.RetryBackoffMax = 0

	if err := zeroes.Validate(); err != nil {
		t.Errorf("Expected zero workers, linger, retries and backoffs to be valid. Got: %v", err)
	}
}

func Test_BackoffBoundDoesNotOverflow(t *testing.T) {
	s := DefaultSettings()
	s.RetryBackoff = 1
	s.RetryBackoffMax = math.MaxInt64

	if got := backoffBound(s, 1000); got <= 0 {
		t.Errorf("Expected a positive bound after many doublings. Got: %v", got)
	}

	s.RetryBackoff = math.MaxInt64/2 + 1

	if got := backoffBound(s, 1000); got != s.RetryBackoff {
		t.Errorf("Expected the bound to stay at %v. Got: %v", s.RetryBackoff, got)
	}
}

func Test_ValidateNamesTheSetting(t *testing.T) {
	invalid := map[string]func(*Settings){
		"workers":           func(s *Settings) { s.Workers = -1 },
		"queue size":        func(s *Settings) { s.QueueSize = 0 },
		"batch size":        func(s *Settings) { s.BatchSize = 0 },
		"batch linger":      func(s *Settings) { s.BatchLinger = -1 },
		"batch timeout":     func(s *Settings) { s.BatchTimeout = -1 },
		"retries":           func(s *Settings) { s.Retries = -1 },
		"retry backoff":     func(s *Settings) { s.RetryBackoff = -1 },
		"retry backoff max": func(s *Settings) { s.RetryBackoffMax = -1 },
	}

	for name, change := range invalid {
		s := DefaultSettings()
		change(&s)

		if err := s.Validate(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("Expected the error to name %v. Got: %v", name, err)
		}
	}
}
