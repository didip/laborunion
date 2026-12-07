package laborunion

import (
	"context"
	"fmt"
	"runtime"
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

func newPool[T any](t *testing.T, worker func(context.Context, []T) error, opts ...Option[T]) *Pool[T] {
	t.Helper()

	p, err := New(worker, opts...)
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

func countingWorker(processed *atomic.Int64) func(context.Context, []int) error {
	return func(ctx context.Context, batch []int) error {
		processed.Add(int64(len(batch)))
		return nil
	}
}

func Test_BasicConsumption(t *testing.T) {
	var processed atomic.Int64

	p := newPool(t, countingWorker(&processed))
	p.SetWorkerCount(5)

	for i := range 10 {
		if err := p.Submit(t.Context(), i); err != nil {
			t.Fatalf("Failed to submit: %v", err)
		}
	}

	if err := p.Wait(t.Context()); err != nil {
		t.Fatalf("Failed to wait: %v", err)
	}
	if processed.Load() != 10 {
		t.Fatalf("Expected 10 tasks to be processed. Got: %v", processed.Load())
	}
}

func Test_WaitLeavesPoolUsable(t *testing.T) {
	var processed atomic.Int64

	p := newPool(t, countingWorker(&processed))
	p.SetQueueSize(10)
	p.SetWorkerCount(2)

	for round := int64(1); round <= 2; round++ {
		for i := range 20 {
			p.Submit(t.Context(), i)
		}
		if err := p.Wait(t.Context()); err != nil {
			t.Fatalf("Failed to wait: %v", err)
		}
		if processed.Load() != round*20 {
			t.Fatalf("Expected %v tasks after round %v. Got: %v", round*20, round, processed.Load())
		}
	}
}

func Test_Getters(t *testing.T) {
	release := make(chan struct{})

	p := newPool(t, func(ctx context.Context, batch []int) error {
		<-release
		return nil
	})
	defer close(release)

	p.SetQueueSize(10)
	p.SetWorkerCount(1)

	if p.WorkerCount() != 1 {
		t.Fatalf("Expected worker count of 1. Got: %v", p.WorkerCount())
	}

	for i := range 4 {
		p.Submit(t.Context(), i)
	}

	if !eventually(func() bool { return p.InFlight() == 1 && p.Queued() == 3 }) {
		t.Fatalf("Expected 1 in flight and 3 queued. Got: %v in flight, %v queued", p.InFlight(), p.Queued())
	}
}

func Test_Hooks(t *testing.T) {
	var started, stopped, batches, succeeded atomic.Int64

	p := newPool(t,
		func(ctx context.Context, batch []int) error { return nil },
		WithOnWorkerStart[int](func() { started.Add(1) }),
		WithOnWorkerStop[int](func() { stopped.Add(1) }),
		WithOnBatch(func(batch []int) { batches.Add(1) }),
		WithOnSuccess(func(batch []int) { succeeded.Add(int64(len(batch))) }),
	)

	p.SetWorkerCount(3)
	if !eventually(func() bool { return started.Load() == 3 }) {
		t.Fatalf("Expected 3 workers to start. Got: %v", started.Load())
	}

	p.SetWorkerCount(1)
	if !eventually(func() bool { return stopped.Load() == 2 }) {
		t.Fatalf("Expected 2 workers to stop. Got: %v", stopped.Load())
	}

	p.Submit(t.Context(), 1)
	p.Wait(t.Context())

	if batches.Load() != 1 {
		t.Fatalf("Expected OnBatch to be called once. Got: %v", batches.Load())
	}
	if succeeded.Load() != 1 {
		t.Fatalf("Expected OnSuccess to report 1 task. Got: %v", succeeded.Load())
	}
}

func Test_FullBatchIsHandedOver(t *testing.T) {
	sizes := make(chan int, 10)

	p := newPool(t, func(ctx context.Context, batch []int) error {
		sizes <- len(batch)
		return nil
	})
	p.SetQueueSize(10)
	p.SetBatchSize(5)
	p.SetBatchLinger(time.Minute)

	for i := range 5 {
		p.Submit(t.Context(), i)
	}
	p.SetWorkerCount(1)

	select {
	case size := <-sizes:
		if size != 5 {
			t.Fatalf("Expected a batch of 5. Got: %v", size)
		}
	case <-time.After(testTimeout):
		t.Fatalf("Full batch was never processed")
	}
}

func Test_TrySubmit(t *testing.T) {
	p := newPool(t, func(ctx context.Context, batch []int) error { return nil })

	if !p.TrySubmit(1) {
		t.Fatalf("Expected TrySubmit to accept a task into an empty queue")
	}
	if p.TrySubmit(2) {
		t.Fatalf("Expected TrySubmit to reject a task when the queue is full")
	}
}

func Test_SubmitHonorsContext(t *testing.T) {
	p := newPool(t, func(ctx context.Context, batch []int) error { return nil })
	p.Submit(t.Context(), 1)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	if err := p.Submit(ctx, 2); err != context.DeadlineExceeded {
		t.Fatalf("Expected context.DeadlineExceeded from a full queue. Got: %v", err)
	}
}

func Test_FailureHookReceivesBatch(t *testing.T) {
	failed := make(chan []int, 1)

	p := newPool(t,
		func(ctx context.Context, batch []int) error { return fmt.Errorf("always failing") },
		WithOnFailure(func(batch []int, err error) { failed <- batch }),
	)
	p.SetRetries(0)
	p.SetWorkerCount(1)

	p.Submit(t.Context(), 42)

	select {
	case batch := <-failed:
		if len(batch) != 1 || batch[0] != 42 {
			t.Fatalf("Expected the failed batch [42]. Got: %v", batch)
		}
	case <-time.After(testTimeout):
		t.Fatalf("OnFailure hook was never called")
	}
}

func Test_WorkerPanicIsRecovered(t *testing.T) {
	failed := make(chan error, 1)

	p := newPool(t,
		func(ctx context.Context, batch []int) error { panic("boom") },
		WithOnFailure(func(batch []int, err error) { failed <- err }),
	)
	p.SetRetries(0)
	p.SetWorkerCount(1)

	p.Submit(t.Context(), 1)

	select {
	case err := <-failed:
		panicErr, ok := err.(*PanicError)
		if !ok {
			t.Fatalf("Expected a *PanicError. Got: %v", err)
		}
		if panicErr.Value != "boom" {
			t.Fatalf("Expected panic value boom. Got: %v", panicErr.Value)
		}
		if len(panicErr.Stack) == 0 {
			t.Fatalf("Expected the panic stack to be captured")
		}
	case <-time.After(testTimeout):
		t.Fatalf("OnFailure hook was never called")
	}
}

func Test_ShutdownDrainsQueue(t *testing.T) {
	var processed atomic.Int64

	p := newPool(t, countingWorker(&processed))
	p.SetQueueSize(100)
	p.SetBatchSize(7)
	p.SetWorkerCount(3)

	for i := range 100 {
		p.Submit(t.Context(), i)
	}

	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatalf("Failed to shut down: %v", err)
	}
	if processed.Load() != 100 {
		t.Fatalf("Expected 100 tasks to be processed before shutdown returned. Got: %v", processed.Load())
	}
}

func Test_ShutdownRejectsFurtherUse(t *testing.T) {
	var emptyBatches atomic.Int64

	p := newPool(t, func(ctx context.Context, batch []int) error {
		if len(batch) == 0 {
			emptyBatches.Add(1)
		}
		return nil
	})
	p.SetWorkerCount(2)
	p.Submit(t.Context(), 1)

	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatalf("Failed to shut down: %v", err)
	}

	if err := p.Submit(t.Context(), 2); err != ErrClosed {
		t.Fatalf("Expected ErrClosed from Submit after shutdown. Got: %v", err)
	}
	if p.TrySubmit(3) {
		t.Fatalf("Expected TrySubmit to reject after shutdown")
	}
	if err := p.SetWorkerCount(1); err != ErrClosed {
		t.Fatalf("Expected ErrClosed from SetWorkerCount after shutdown. Got: %v", err)
	}
	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatalf("Expected a second shutdown to succeed. Got: %v", err)
	}
	if emptyBatches.Load() != 0 {
		t.Fatalf("Worker was called %v times with an empty batch", emptyBatches.Load())
	}
}

func Test_ShutdownAbortsWhenContextEnds(t *testing.T) {
	var failed, aborted atomic.Int64
	started := make(chan struct{}, 1)

	p := newPool(t,
		func(ctx context.Context, batch []int) error {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		},
		WithOnFailure(func(batch []int, err error) {
			failed.Add(int64(len(batch)))
			if err == ErrAborted {
				aborted.Add(int64(len(batch)))
			}
		}),
	)
	p.SetQueueSize(10)
	p.SetWorkerCount(1)

	p.Submit(t.Context(), 0)
	<-started
	for i := 1; i < 5; i++ {
		p.Submit(t.Context(), i)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if err := p.Shutdown(ctx); err != context.DeadlineExceeded {
		t.Fatalf("Expected context.DeadlineExceeded from shutdown. Got: %v", err)
	}
	if !eventually(func() bool { return failed.Load() == 5 }) {
		t.Fatalf("Expected all 5 tasks to reach the failure hook. Got: %v", failed.Load())
	}
	if aborted.Load() != 4 {
		t.Fatalf("Expected 4 queued tasks to be reported with ErrAborted. Got: %v", aborted.Load())
	}
}

func Test_ShutdownWithoutWorkersAbortsQueue(t *testing.T) {
	var aborted atomic.Int64

	p := newPool(t,
		func(ctx context.Context, batch []int) error { return nil },
		WithOnFailure(func(batch []int, err error) {
			if err == ErrAborted {
				aborted.Add(int64(len(batch)))
			}
		}),
	)
	p.SetQueueSize(10)

	for i := range 3 {
		p.Submit(t.Context(), i)
	}

	if err := p.Shutdown(t.Context()); err != ErrAborted {
		t.Fatalf("Expected ErrAborted from shutdown without workers. Got: %v", err)
	}
	if aborted.Load() != 3 {
		t.Fatalf("Expected 3 queued tasks to be reported with ErrAborted. Got: %v", aborted.Load())
	}
}

func Test_ShutdownLeavesNoGoroutines(t *testing.T) {
	var processed atomic.Int64

	baseline := runtime.NumGoroutine()

	p := newPool(t, countingWorker(&processed))
	p.SetQueueSize(50)
	p.SetBatchSize(4)
	p.SetWorkerCount(10)

	for i := range 200 {
		p.Submit(t.Context(), i)
	}

	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatalf("Failed to shut down: %v", err)
	}
	if !eventually(func() bool { return runtime.NumGoroutine() <= baseline }) {
		t.Fatalf("Expected at most %v goroutines after shutdown. Got: %v", baseline, runtime.NumGoroutine())
	}
}
