package laborunion

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func Test_PartialBatchIsFlushed(t *testing.T) {
	var processed atomic.Int64

	p := newPool(t, countingWorker(&processed))
	p.SetQueueSize(10)
	p.SetBatchSize(5)
	p.SetBatchLinger(20 * time.Millisecond)
	p.SetWorkerCount(1)

	for i := range 3 {
		p.Submit(t.Context(), i)
	}

	if !eventually(func() bool { return processed.Load() == 3 }) {
		t.Fatalf("Expected 3 tasks in a partial batch to be processed. Got: %v", processed.Load())
	}
}

func Test_SetQueueSizeKeepsBufferedTasks(t *testing.T) {
	var processed atomic.Int64

	p := newPool(t, countingWorker(&processed))
	p.SetQueueSize(10)

	for i := range 5 {
		p.Submit(t.Context(), i)
	}

	p.SetQueueSize(20)
	p.SetQueueSize(2)
	p.SetWorkerCount(1)

	if !eventually(func() bool { return processed.Load() == 5 }) {
		t.Fatalf("Expected 5 buffered tasks to survive SetQueueSize. Got: %v", processed.Load())
	}
}

func Test_SetQueueSizeReleasesBlockedSubmitter(t *testing.T) {
	p := newPool(t, func(ctx context.Context, batch []int) error { return nil })
	p.Submit(t.Context(), 1)

	result := make(chan error, 1)
	go func() {
		result <- p.Submit(t.Context(), 2)
	}()

	time.Sleep(50 * time.Millisecond)
	p.SetQueueSize(10)

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("Blocked submitter failed after SetQueueSize: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatalf("Blocked submitter was never released by SetQueueSize")
	}
}

func Test_RetriesAreAdditionalAttempts(t *testing.T) {
	var calls atomic.Int64
	failed := make(chan struct{}, 1)

	p := newPool(t,
		func(ctx context.Context, batch []int) error {
			calls.Add(1)
			return fmt.Errorf("always failing")
		},
		WithOnFailure(func(batch []int, err error) { failed <- struct{}{} }),
	)
	p.SetRetries(2)
	p.SetRetryBackoff(time.Millisecond)
	p.SetWorkerCount(1)

	p.Submit(t.Context(), 1)

	select {
	case <-failed:
	case <-time.After(testTimeout):
		t.Fatalf("OnFailure hook was never called")
	}

	if calls.Load() != 3 {
		t.Fatalf("Expected 1 attempt + 2 retries = 3 calls. Got: %v", calls.Load())
	}
}

func Test_NoSleepAfterFinalAttempt(t *testing.T) {
	failed := make(chan struct{}, 1)

	p := newPool(t,
		func(ctx context.Context, batch []int) error { return fmt.Errorf("always failing") },
		WithOnFailure(func(batch []int, err error) { failed <- struct{}{} }),
	)
	p.SetRetries(0)
	p.SetRetryBackoff(time.Minute)
	p.SetWorkerCount(1)

	p.Submit(t.Context(), 1)

	select {
	case <-failed:
	case <-time.After(time.Second):
		t.Fatalf("OnFailure hook was delayed by a retry sleep after the final attempt")
	}
}

func Test_ZeroRetryBackoffDoesNotPanic(t *testing.T) {
	var calls atomic.Int64
	failed := make(chan error, 1)

	p := newPool(t,
		func(ctx context.Context, batch []int) error {
			calls.Add(1)
			return fmt.Errorf("always failing")
		},
		WithOnFailure(func(batch []int, err error) { failed <- err }),
	)
	p.SetRetries(2)
	p.SetRetryBackoff(0)
	p.SetWorkerCount(1)

	p.Submit(t.Context(), 1)

	select {
	case err := <-failed:
		if _, panicked := err.(*PanicError); panicked {
			t.Fatalf("Retrying with zero backoff panicked: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatalf("OnFailure hook was never called")
	}

	if calls.Load() != 3 {
		t.Fatalf("Expected 3 calls with zero backoff. Got: %v", calls.Load())
	}
}

func Test_ConcurrentSetWorkerCountSpawnsExactCount(t *testing.T) {
	var started atomic.Int64

	p := newPool(t,
		func(ctx context.Context, batch []int) error { return nil },
		WithOnWorkerStart[int](func() { started.Add(1) }),
	)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			<-start
			p.SetWorkerCount(5)
		})
	}
	close(start)
	wg.Wait()

	if !eventually(func() bool { return started.Load() == 5 }) {
		t.Fatalf("Expected 5 workers to start. Got: %v", started.Load())
	}

	time.Sleep(20 * time.Millisecond)

	if started.Load() != 5 {
		t.Fatalf("Expected exactly 5 workers to be spawned. Got: %v", started.Load())
	}
}

func Test_InvalidSettingsAreRejected(t *testing.T) {
	p := newPool(t, func(ctx context.Context, batch []int) error { return nil })

	if err := p.SetBatchSize(0); err == nil {
		t.Errorf("Expected an error for batch size 0")
	}
	if err := p.SetQueueSize(0); err == nil {
		t.Errorf("Expected an error for queue size 0")
	}
	if err := p.SetBatchLinger(-time.Second); err == nil {
		t.Errorf("Expected an error for negative batch linger")
	}
	if err := p.SetRetries(-1); err == nil {
		t.Errorf("Expected an error for negative retries")
	}
	if err := p.SetRetryBackoff(-time.Second); err == nil {
		t.Errorf("Expected an error for negative retry backoff")
	}
}

func Test_NewWithoutWorkerFunction(t *testing.T) {
	p, err := New[int](nil)
	if err == nil {
		t.Errorf("Expected an error when creating a pool without a worker function")
	}
	if p != nil {
		t.Errorf("Expected no pool without a worker function")
	}
}

func Test_ShrinkingKeepsQueuedTasks(t *testing.T) {
	var processed, stopped atomic.Int64

	p := newPool(t,
		countingWorker(&processed),
		WithOnWorkerStop[int](func() { stopped.Add(1) }),
	)
	p.SetQueueSize(10)
	p.SetBatchSize(3)
	p.SetBatchLinger(time.Minute)
	p.SetWorkerCount(1)

	p.Submit(t.Context(), 1)
	p.Submit(t.Context(), 2)

	time.Sleep(20 * time.Millisecond)

	p.SetWorkerCount(0)
	if !eventually(func() bool { return stopped.Load() == 1 }) {
		t.Fatalf("Worker never stopped after shrinking to 0")
	}

	p.SetBatchSize(1)
	p.SetWorkerCount(1)

	if !eventually(func() bool { return processed.Load() == 2 }) {
		t.Fatalf("Expected 2 queued tasks to survive shrinking. Got: %v", processed.Load())
	}
}

func Test_NegativeWorkerCountIsRejected(t *testing.T) {
	p := newPool(t, func(ctx context.Context, batch []int) error { return nil })

	result := make(chan error, 1)
	go func() {
		result <- p.SetWorkerCount(-1)
	}()

	select {
	case err := <-result:
		if err == nil {
			t.Fatalf("Expected an error for a negative worker count")
		}
	case <-time.After(testTimeout):
		t.Fatalf("SetWorkerCount(-1) blocked forever")
	}

	if p.WorkerCount() != 0 {
		t.Fatalf("Expected worker count to stay 0. Got: %v", p.WorkerCount())
	}
}

func Test_StressEveryAcceptedTaskHasOneOutcome(t *testing.T) {
	var mu sync.Mutex
	outcomes := make(map[int]int)
	record := func(batch []int) {
		mu.Lock()
		for _, id := range batch {
			outcomes[id]++
		}
		mu.Unlock()
	}

	var emptyBatches atomic.Int64

	p := newPool(t,
		func(ctx context.Context, batch []int) error {
			if len(batch) == 0 {
				emptyBatches.Add(1)
				return nil
			}
			if batch[0]%3 == 0 {
				return fmt.Errorf("failing batch")
			}
			if batch[0]%7 == 0 {
				panic("panicking batch")
			}
			return nil
		},
		WithOnSuccess(record),
		WithOnFailure(func(batch []int, err error) { record(batch) }),
	)
	p.SetRetries(1)
	p.SetRetryBackoff(0)
	p.SetQueueSize(16)
	p.SetBatchLinger(time.Millisecond)
	p.SetWorkerCount(4)

	var nextID, accepted atomic.Int64
	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			for {
				id := int(nextID.Add(1))
				if err := p.Submit(t.Context(), id); err != nil {
					return
				}
				accepted.Add(1)
			}
		})
	}

	wg.Go(func() {
		for i := 0; ; i++ {
			if err := p.SetWorkerCount(1 + i%8); err != nil {
				return
			}
			p.SetBatchSize(1 + i%10)
			p.SetQueueSize(1 + i%50)
			time.Sleep(time.Millisecond)
		}
	})

	time.Sleep(300 * time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	if err := p.Shutdown(ctx); err != nil {
		t.Fatalf("Failed to shut down: %v", err)
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()

	if int64(len(outcomes)) != accepted.Load() {
		t.Fatalf("Expected %v tasks to have an outcome. Got: %v", accepted.Load(), len(outcomes))
	}
	for id, count := range outcomes {
		if count != 1 {
			t.Fatalf("Expected task %v to have exactly 1 outcome. Got: %v", id, count)
		}
	}
	if emptyBatches.Load() != 0 {
		t.Fatalf("Worker was called %v times with an empty batch", emptyBatches.Load())
	}
}
