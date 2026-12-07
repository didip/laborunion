package laborunion

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type testConfig struct {
	Workers   int
	BatchSize int
}

func testSettings(c testConfig) Settings {
	s := DefaultSettings()
	s.Workers = c.Workers
	s.BatchSize = c.BatchSize
	return s
}

func Test_LiveSetAndGet(t *testing.T) {
	var changes []string

	l := NewLive(testConfig{Workers: 1, BatchSize: 1})
	l.OnChange(func(old, next testConfig) {
		changes = append(changes, fmt.Sprintf("%v->%v", old.Workers, next.Workers))
	})

	if err := l.Set(testConfig{Workers: 2, BatchSize: 1}); err != nil {
		t.Fatalf("Failed to set config: %v", err)
	}
	if err := l.Set(testConfig{Workers: 3, BatchSize: 1}); err != nil {
		t.Fatalf("Failed to set config: %v", err)
	}

	if l.Get().Workers != 3 {
		t.Fatalf("Expected 3 workers in the current config. Got: %v", l.Get().Workers)
	}
	if strings.Join(changes, ",") != "1->2,2->3" {
		t.Fatalf("Expected changes 1->2,2->3. Got: %v", changes)
	}
}

func Test_LiveFunctionsRunInRegistrationOrder(t *testing.T) {
	var order []string

	l := NewLive(1)
	l.OnValidate(func(next int) error { order = append(order, "validate 1"); return nil })
	l.OnValidate(func(next int) error { order = append(order, "validate 2"); return nil })
	l.OnChange(func(old, next int) { order = append(order, "change 1") })
	l.OnChange(func(old, next int) { order = append(order, "change 2") })

	l.Set(2)

	if got := strings.Join(order, ", "); got != "validate 1, validate 2, change 1, change 2" {
		t.Fatalf("Expected hooks to run in registration order. Got: %v", got)
	}
}

func Test_LiveInvalidArgumentsAreRejected(t *testing.T) {
	l := NewLive(1)
	p := newPool(t, noopWorker)
	settings := func(int) Settings { return DefaultSettings() }

	results := map[string]error{
		"OnValidate(nil)":       l.OnValidate(nil),
		"OnChange(nil)":         l.OnChange(nil),
		"OnError(nil)":          l.OnError(nil),
		"Watch(nil source)":     l.Watch(t.Context(), nil),
		"Bind(nil live)":        Bind(nil, p, settings),
		"Bind(nil pool)":        Bind[int](l, nil, settings),
		"Bind(nil settings)":    Bind(l, p, nil),
		"Bind(invalid current)": Bind(l, p, func(int) Settings { return Settings{} }),
	}

	for call, err := range results {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("Expected ErrInvalid from %v. Got: %v", call, err)
		}
	}
}

func Test_LiveRejectedConfigChangesNothing(t *testing.T) {
	var notified atomic.Int64

	first := newPool(t, noopWorker)
	second := newPool(t, noopWorker)

	l := NewLive(testConfig{Workers: 2, BatchSize: 4})

	if err := Bind(l, first, testSettings); err != nil {
		t.Fatalf("Failed to bind first pool: %v", err)
	}
	l.OnValidate(func(next testConfig) error {
		if next.Workers > 10 {
			return fmt.Errorf("too many workers")
		}
		return nil
	})
	if err := Bind(l, second, testSettings); err != nil {
		t.Fatalf("Failed to bind second pool: %v", err)
	}
	l.OnChange(func(old, next testConfig) { notified.Add(1) })

	if err := l.Set(testConfig{Workers: 50, BatchSize: 8}); err == nil {
		t.Fatalf("Expected the validate hook to reject 50 workers")
	}
	if err := l.Set(testConfig{Workers: 3, BatchSize: 0}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Expected ErrInvalid from the bound pools for batch size 0. Got: %v", err)
	}

	if l.Get() != (testConfig{Workers: 2, BatchSize: 4}) {
		t.Fatalf("Expected the config to stay unchanged. Got: %+v", l.Get())
	}
	if first.Settings().Workers != 2 || second.Settings().Workers != 2 {
		t.Fatalf("Expected both pools to stay at 2 workers. Got: %v and %v", first.Settings().Workers, second.Settings().Workers)
	}
	if notified.Load() != 0 {
		t.Fatalf("Expected no change to be announced. Got: %v", notified.Load())
	}
}

func Test_BindAdaptsRunningPool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started, stopped, processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.OnWorkerStart(func() { started.Add(1) })
		p.OnWorkerStop(func() { stopped.Add(1) })

		l := NewLive(testConfig{Workers: 2, BatchSize: 1})
		if err := Bind(l, p, testSettings); err != nil {
			t.Fatalf("Failed to bind: %v", err)
		}
		synctest.Wait()
		if started.Load() != 1 {
			t.Fatalf("Expected 1 more worker to start on bind. Got: %v", started.Load())
		}

		l.Set(testConfig{Workers: 6, BatchSize: 3})
		synctest.Wait()
		if started.Load() != 5 {
			t.Fatalf("Expected 5 more workers after growing. Got: %v", started.Load())
		}
		if p.Settings().BatchSize != 3 {
			t.Fatalf("Expected batch size 3. Got: %v", p.Settings().BatchSize)
		}

		l.Set(testConfig{Workers: 1, BatchSize: 3})
		synctest.Wait()
		if stopped.Load() != 5 {
			t.Fatalf("Expected 5 workers to stop after shrinking. Got: %v", stopped.Load())
		}

		for i := range 10 {
			p.Submit(t.Context(), i)
		}
		p.Wait(t.Context())

		if processed.Load() != 10 {
			t.Fatalf("Expected 10 tasks to be processed. Got: %v", processed.Load())
		}
	})
}

func Test_WorkerReadsLiveConfig(t *testing.T) {
	seen := make(chan int, 2)

	l := NewLive(testConfig{Workers: 1, BatchSize: 1})

	p := newPool(t, func(ctx context.Context, batch []int) error {
		seen <- l.Get().BatchSize
		return nil
	})

	p.Submit(t.Context(), 1)
	p.Wait(t.Context())

	l.Set(testConfig{Workers: 1, BatchSize: 77})

	p.Submit(t.Context(), 2)
	p.Wait(t.Context())

	if first, second := <-seen, <-seen; first != 1 || second != 77 {
		t.Fatalf("Expected the worker to see 1 then 77. Got: %v then %v", first, second)
	}
}

func Test_ClosedBoundPoolIsReported(t *testing.T) {
	var first, second []error

	p := newPool(t, noopWorker)

	l := NewLive(testConfig{Workers: 1, BatchSize: 1})
	l.OnError(func(err error) { first = append(first, err) })
	l.OnError(func(err error) { second = append(second, err) })

	if err := Bind(l, p, testSettings); err != nil {
		t.Fatalf("Failed to bind: %v", err)
	}
	p.Shutdown(t.Context())

	if err := l.Set(testConfig{Workers: 2, BatchSize: 1}); err != nil {
		t.Fatalf("Failed to set config: %v", err)
	}

	if len(first) != 1 || first[0] != ErrClosed {
		t.Fatalf("Expected the first error hook to receive ErrClosed. Got: %v", first)
	}
	if len(second) != 1 || second[0] != ErrClosed {
		t.Fatalf("Expected the second error hook to receive ErrClosed. Got: %v", second)
	}
}
