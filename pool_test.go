package laborunion

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func Test_NewRunsWithDefaultSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))

		if p.Settings() != DefaultSettings() {
			t.Fatalf("Expected a new pool to run with %+v. Got: %+v", DefaultSettings(), p.Settings())
		}

		p.Submit(t.Context(), 1)
		p.Wait(t.Context())

		if processed.Load() != 1 {
			t.Fatalf("Expected a new pool to process tasks without further setup. Got: %v", processed.Load())
		}
	})
}

func Test_NewWithoutWorkerFunction(t *testing.T) {
	p, err := New[int](nil)
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("Expected ErrInvalid when creating a pool without a worker function. Got: %v", err)
	}
	if p != nil {
		t.Errorf("Expected no pool without a worker function")
	}
}

func Test_BasicConsumption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.SetWorkers(5)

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
	})
}

func Test_WaitLeavesPoolUsable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.SetQueueSize(10)
		p.SetWorkers(2)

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
	})
}

func Test_Stats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})

		p := newPool(t, func(ctx context.Context, batch []int) error {
			<-release
			if batch[0] == 1 {
				return fmt.Errorf("always failing")
			}
			if batch[0] == 2 {
				panic("boom")
			}
			return nil
		})
		p.SetQueueSize(10)
		p.SetRetries(1)
		p.SetRetryBackoff(0)

		for i := range 4 {
			p.Submit(t.Context(), i)
		}
		synctest.Wait()

		want := Stats{Submitted: 4, Queued: 3, InFlight: 1, Workers: 1}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}

		close(release)
		p.Wait(t.Context())

		want = Stats{Submitted: 4, Succeeded: 2, Failed: 2, Retries: 2, Panics: 2, Workers: 1}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}
	})
}

func Test_Hooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started, stopped, batches, succeeded atomic.Int64

		p := newPool(t, noopWorker)
		p.OnWorkerStart(func() { started.Add(1) })
		p.OnWorkerStop(func() { stopped.Add(1) })
		p.OnBatch(func(batch []int) { batches.Add(1) })
		p.OnSuccess(func(batch []int) { succeeded.Add(int64(len(batch))) })

		p.SetWorkers(3)
		synctest.Wait()
		if started.Load() != 2 {
			t.Fatalf("Expected 2 more workers to start. Got: %v", started.Load())
		}

		p.SetWorkers(1)
		synctest.Wait()
		if stopped.Load() != 2 {
			t.Fatalf("Expected 2 workers to stop. Got: %v", stopped.Load())
		}

		p.Submit(t.Context(), 1)
		p.Wait(t.Context())

		if batches.Load() != 1 {
			t.Fatalf("Expected OnBatch hooks to run once. Got: %v", batches.Load())
		}
		if succeeded.Load() != 1 {
			t.Fatalf("Expected OnSuccess hooks to report 1 task. Got: %v", succeeded.Load())
		}
	})
}

func Test_HooksRunInRegistrationOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var order []string

		record := func(name string) {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
		}

		p := newPool(t, noopWorker)
		p.OnBatch(func(batch []int) { record("batch 1") })
		p.OnBatch(func(batch []int) { record("batch 2") })
		p.OnSuccess(func(batch []int) { record("success 1") })
		p.OnSuccess(func(batch []int) { record("success 2") })

		p.Submit(t.Context(), 1)
		p.Wait(t.Context())

		mu.Lock()
		defer mu.Unlock()

		if got := strings.Join(order, ", "); got != "batch 1, batch 2, success 1, success 2" {
			t.Fatalf("Expected hooks to run in registration order. Got: %v", got)
		}
	})
}

func Test_FullBatchIsHandedOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sizes []int

		p := newIdlePool(t, func(ctx context.Context, batch []int) error {
			sizes = append(sizes, len(batch))
			return nil
		})
		p.SetQueueSize(10)
		p.SetBatchSize(5)
		p.SetBatchLinger(time.Minute)

		for i := range 5 {
			p.Submit(t.Context(), i)
		}
		p.SetWorkers(1)
		synctest.Wait()

		if len(sizes) != 1 || sizes[0] != 5 {
			t.Fatalf("Expected one batch of 5 without waiting for the linger. Got: %v", sizes)
		}
	})
}

func Test_PartialBatchIsFlushed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.SetQueueSize(10)
		p.SetBatchSize(5)
		p.SetBatchLinger(20 * time.Millisecond)
		synctest.Wait()

		for i := range 3 {
			p.Submit(t.Context(), i)
		}
		synctest.Wait()

		if processed.Load() != 0 {
			t.Fatalf("Expected the partial batch to wait for the linger. Got: %v", processed.Load())
		}

		time.Sleep(20 * time.Millisecond)
		synctest.Wait()

		if processed.Load() != 3 {
			t.Fatalf("Expected 3 tasks in a partial batch to be processed. Got: %v", processed.Load())
		}
	})
}

func Test_TrySubmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newIdlePool(t, noopWorker)

		if err := p.TrySubmit(1); err != nil {
			t.Fatalf("Expected TrySubmit to accept a task into an empty queue. Got: %v", err)
		}
		if err := p.TrySubmit(2); err != ErrFull {
			t.Fatalf("Expected ErrFull when the queue is full. Got: %v", err)
		}
	})
}

func Test_SubmitHonorsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newIdlePool(t, noopWorker)
		p.Submit(t.Context(), 1)

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()

		if err := p.Submit(ctx, 2); err != context.DeadlineExceeded {
			t.Fatalf("Expected context.DeadlineExceeded from a full queue. Got: %v", err)
		}
	})
}

func Test_SetQueueSizeKeepsQueuedTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newIdlePool(t, countingWorker(&processed))
		p.SetQueueSize(10)

		for i := range 5 {
			p.Submit(t.Context(), i)
		}

		p.SetQueueSize(20)
		p.SetQueueSize(2)
		p.SetWorkers(1)
		p.Wait(t.Context())

		if processed.Load() != 5 {
			t.Fatalf("Expected 5 queued tasks to survive SetQueueSize. Got: %v", processed.Load())
		}
	})
}

func Test_SetQueueSizeReleasesBlockedSubmitter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newIdlePool(t, noopWorker)
		p.Submit(t.Context(), 1)

		result := make(chan error, 1)
		go func() {
			result <- p.Submit(t.Context(), 2)
		}()
		synctest.Wait()

		if len(result) != 0 {
			t.Fatalf("Expected the submitter to block on a full queue")
		}

		p.SetQueueSize(10)

		if err := <-result; err != nil {
			t.Fatalf("Blocked submitter failed after SetQueueSize: %v", err)
		}
	})
}

func Test_ShrinkingKeepsQueuedTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed, stopped atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.OnWorkerStop(func() { stopped.Add(1) })
		p.SetQueueSize(10)
		p.SetBatchSize(3)
		p.SetBatchLinger(time.Minute)

		p.Submit(t.Context(), 1)
		p.Submit(t.Context(), 2)
		synctest.Wait()

		p.SetWorkers(0)
		synctest.Wait()
		if stopped.Load() != 1 {
			t.Fatalf("Worker never stopped after shrinking to 0")
		}

		p.SetBatchSize(1)
		p.SetWorkers(1)
		p.Wait(t.Context())

		if processed.Load() != 2 {
			t.Fatalf("Expected 2 queued tasks to survive shrinking. Got: %v", processed.Load())
		}
	})
}

func Test_ConcurrentSetWorkersSpawnsExactCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Int64

		p := newPool(t, noopWorker)
		p.OnWorkerStart(func() { started.Add(1) })

		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				<-start
				p.SetWorkers(5)
			})
		}
		close(start)
		wg.Wait()
		synctest.Wait()

		if started.Load() != 4 {
			t.Fatalf("Expected exactly 4 more workers to be spawned. Got: %v", started.Load())
		}
	})
}

func Test_NegativeWorkersIsRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(t, noopWorker)

		if err := p.SetWorkers(-1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Expected ErrInvalid for negative workers. Got: %v", err)
		}
		if p.Settings().Workers != 1 {
			t.Fatalf("Expected workers to stay 1. Got: %v", p.Settings().Workers)
		}
	})
}

func Test_InvalidArgumentsAreRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(t, noopWorker)
		before := p.Settings()

		results := map[string]error{
			"SetWorkers(-1)":         p.SetWorkers(-1),
			"SetQueueSize(0)":        p.SetQueueSize(0),
			"SetBatchSize(0)":        p.SetBatchSize(0),
			"SetBatchLinger(-1s)":    p.SetBatchLinger(-time.Second),
			"SetBatchTimeout(-1)":    p.SetBatchTimeout(-time.Second),
			"SetRetries(-1)":         p.SetRetries(-1),
			"SetRetryBackoff(-1)":    p.SetRetryBackoff(-time.Second),
			"SetRetryBackoffMax(-1)": p.SetRetryBackoffMax(-time.Second),
			"SetWorker(nil)":         p.SetWorker(nil),
			"OnBatch(nil)":           p.OnBatch(nil),
			"OnSuccess(nil)":         p.OnSuccess(nil),
			"OnFailure(nil)":         p.OnFailure(nil),
			"OnWorkerStart(nil)":     p.OnWorkerStart(nil),
			"OnWorkerStop(nil)":      p.OnWorkerStop(nil),
		}

		for call, err := range results {
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("Expected ErrInvalid from %v. Got: %v", call, err)
			}
		}

		if p.Settings() != before {
			t.Fatalf("Expected settings to stay %+v. Got: %+v", before, p.Settings())
		}
	})
}

func Test_ApplyReplacesAllSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(t, noopWorker)

		want := Settings{
			Workers:         3,
			QueueSize:       40,
			BatchSize:       7,
			BatchLinger:     time.Second,
			BatchTimeout:    time.Minute,
			Retries:         9,
			RetryBackoff:    time.Minute,
			RetryBackoffMax: time.Hour,
		}

		if err := p.Apply(want); err != nil {
			t.Fatalf("Failed to apply settings: %v", err)
		}
		if p.Settings() != want {
			t.Fatalf("Expected settings %+v. Got: %+v", want, p.Settings())
		}
	})
}

func Test_ApplyIsAllOrNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(t, noopWorker)
		before := p.Settings()

		invalid := DefaultSettings()
		invalid.Workers = 5
		invalid.QueueSize = 99
		invalid.BatchSize = 0

		if err := p.Apply(invalid); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Expected ErrInvalid for invalid settings. Got: %v", err)
		}
		if p.Settings() != before {
			t.Fatalf("Expected settings to stay %+v. Got: %+v", before, p.Settings())
		}
	})
}

func Test_SettersMatchApply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bySetters := newPool(t, noopWorker)
		bySetters.SetWorkers(3)
		bySetters.SetQueueSize(40)
		bySetters.SetBatchSize(7)
		bySetters.SetBatchLinger(time.Second)
		bySetters.SetBatchTimeout(time.Minute)
		bySetters.SetRetries(9)
		bySetters.SetRetryBackoff(time.Minute)
		bySetters.SetRetryBackoffMax(time.Hour)

		byApply := newPool(t, noopWorker)
		byApply.Apply(Settings{
			Workers:         3,
			QueueSize:       40,
			BatchSize:       7,
			BatchLinger:     time.Second,
			BatchTimeout:    time.Minute,
			Retries:         9,
			RetryBackoff:    time.Minute,
			RetryBackoffMax: time.Hour,
		})

		if bySetters.Settings() != byApply.Settings() {
			t.Fatalf("Expected setters and Apply to agree. Got: %+v and %+v", bySetters.Settings(), byApply.Settings())
		}
	})
}

func Test_SetWorkerSwapsFunction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var first, second atomic.Int64

		p := newPool(t, func(ctx context.Context, batch []int) error {
			first.Add(1)
			return nil
		})

		p.Submit(t.Context(), 1)
		p.Wait(t.Context())

		err := p.SetWorker(func(ctx context.Context, batch []int) error {
			second.Add(1)
			return nil
		})
		if err != nil {
			t.Fatalf("Failed to set worker: %v", err)
		}

		p.Submit(t.Context(), 2)
		p.Wait(t.Context())

		if first.Load() != 1 || second.Load() != 1 {
			t.Fatalf("Expected each worker function to run once. Got: first %v, second %v", first.Load(), second.Load())
		}
	})
}

func Test_BatchKeepsWorkerItStartedWith(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var oldCalls, newCalls atomic.Int64
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		failed := make(chan struct{}, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			if oldCalls.Add(1) == 1 {
				started <- struct{}{}
				<-release
			}
			return fmt.Errorf("always failing")
		})
		p.OnFailure(func(batch []int, err error) { failed <- struct{}{} })
		p.SetRetries(2)
		p.SetRetryBackoff(0)

		p.Submit(t.Context(), 1)
		<-started

		p.SetWorker(func(ctx context.Context, batch []int) error {
			newCalls.Add(1)
			return nil
		})
		close(release)

		<-failed

		if oldCalls.Load() != 3 || newCalls.Load() != 0 {
			t.Fatalf("Expected all 3 attempts on the old function. Got: old %v, new %v", oldCalls.Load(), newCalls.Load())
		}
	})
}

func Test_RetriesAreAdditionalAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		failed := make(chan struct{}, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			calls.Add(1)
			return fmt.Errorf("always failing")
		})
		p.OnFailure(func(batch []int, err error) { failed <- struct{}{} })
		p.SetRetries(2)
		p.SetRetryBackoff(time.Millisecond)

		p.Submit(t.Context(), 1)

		<-failed

		if calls.Load() != 3 {
			t.Fatalf("Expected 1 attempt + 2 retries = 3 calls. Got: %v", calls.Load())
		}
	})
}

func Test_PermanentErrorIsNotRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		failed := make(chan error, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			calls.Add(1)
			return Permanent(fmt.Errorf("bad input"))
		})
		p.OnFailure(func(batch []int, err error) { failed <- err })
		p.SetRetries(5)

		p.Submit(t.Context(), 1)

		if err := <-failed; !errors.Is(err, ErrPermanent) {
			t.Fatalf("Expected a permanent error. Got: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("Expected 1 call without retries. Got: %v", calls.Load())
		}
	})
}

func Test_RetryBackoffIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := make(chan struct{}, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			return fmt.Errorf("always failing")
		})
		p.OnFailure(func(batch []int, err error) { failed <- struct{}{} })
		p.SetRetries(4)
		p.SetRetryBackoff(10 * time.Millisecond)
		p.SetRetryBackoffMax(20 * time.Millisecond)

		start := time.Now()
		p.Submit(t.Context(), 1)
		<-failed

		if elapsed := time.Since(start); elapsed > 70*time.Millisecond {
			t.Fatalf("Expected 4 retries to sleep at most 10+20+20+20ms. Got: %v", elapsed)
		}
	})
}

func Test_TaskErrorsSplitTheBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var events []string

		p := newIdlePool(t, func(ctx context.Context, batch []int) error {
			events = append(events, fmt.Sprint("worker ", batch))

			failed := TaskErrors{}
			for i, task := range batch {
				if task == 1 && len(batch) == 5 {
					failed[i] = fmt.Errorf("try again")
				}
				if task == 3 {
					failed[i] = Permanent(fmt.Errorf("bad input"))
				}
			}
			return failed
		})
		p.OnSuccess(func(batch []int) { events = append(events, fmt.Sprint("success ", batch)) })
		p.OnFailure(func(batch []int, err error) { events = append(events, fmt.Sprint("failure ", batch, " ", err)) })
		p.SetQueueSize(5)
		p.SetBatchSize(5)
		p.SetRetryBackoff(0)

		for i := range 5 {
			p.Submit(t.Context(), i)
		}
		p.SetWorkers(1)
		p.Wait(t.Context())

		want := "worker [0 1 2 3 4], success [0 2 4], failure [3] bad input, worker [1], success [1]"
		if got := strings.Join(events, ", "); got != want {
			t.Fatalf("Expected: %v. Got: %v", want, got)
		}

		stats := p.Stats()
		if stats.Succeeded != 4 || stats.Failed != 1 || stats.Retries != 1 {
			t.Fatalf("Expected 4 succeeded, 1 failed, 1 retry. Got: %+v", stats)
		}
	})
}

func Test_TaskErrorsFailEachTaskWithItsOwnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var events []string

		p := newIdlePool(t, func(ctx context.Context, batch []int) error {
			failed := TaskErrors{}
			for i, task := range batch {
				failed[i] = fmt.Errorf("task %v is broken", task)
			}
			return failed
		})
		p.OnFailure(func(batch []int, err error) { events = append(events, fmt.Sprint(batch, " ", err)) })
		p.SetQueueSize(2)
		p.SetBatchSize(2)
		p.SetRetries(1)
		p.SetRetryBackoff(0)

		p.Submit(t.Context(), 7)
		p.Submit(t.Context(), 8)
		p.SetWorkers(1)
		p.Wait(t.Context())

		want := "[7] task 7 is broken, [8] task 8 is broken"
		if got := strings.Join(events, ", "); got != want {
			t.Fatalf("Expected: %v. Got: %v", want, got)
		}
	})
}

func Test_InvalidTaskErrorsFailTheBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		results := make(map[int]error)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			if batch[0] == 1 {
				return TaskErrors{5: fmt.Errorf("outside the batch")}
			}
			return TaskErrors{0: nil}
		})
		p.OnFailure(func(batch []int, err error) { results[batch[0]] = err })

		p.Submit(t.Context(), 1)
		p.Submit(t.Context(), 2)
		p.Wait(t.Context())

		for task, err := range results {
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("Expected ErrInvalid for task %v. Got: %v", task, err)
			}
		}
		if len(results) != 2 || p.Stats().Retries != 0 {
			t.Fatalf("Expected both tasks to fail without retries. Got: %v, %+v", results, p.Stats())
		}
	})
}

func Test_BatchTimeoutCancelsTheAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := make(chan error, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			<-ctx.Done()
			return ctx.Err()
		})
		p.OnFailure(func(batch []int, err error) { failed <- err })
		p.SetBatchTimeout(time.Second)
		p.SetRetries(1)
		p.SetRetryBackoff(0)

		start := time.Now()
		p.Submit(t.Context(), 1)

		if err := <-failed; err != context.DeadlineExceeded {
			t.Fatalf("Expected context.DeadlineExceeded. Got: %v", err)
		}
		if elapsed := time.Since(start); elapsed != 2*time.Second {
			t.Fatalf("Expected 2 attempts of 1s each. Got: %v", elapsed)
		}

		p.Wait(t.Context())
		synctest.Wait()

		want := Stats{Submitted: 1, Failed: 1, Retries: 1, Timeouts: 2, Workers: 1}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}
	})
}

func Test_StuckWorkerIsReportedAsOverdue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})

		p := newPool(t, func(ctx context.Context, batch []int) error {
			<-release
			return nil
		})
		p.SetBatchTimeout(time.Second)

		p.Submit(t.Context(), 1)
		time.Sleep(time.Second)
		synctest.Wait()

		want := Stats{Submitted: 1, InFlight: 1, Workers: 1, Overdue: 1}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}

		close(release)
		p.Wait(t.Context())

		want = Stats{Submitted: 1, Succeeded: 1, Timeouts: 1, Workers: 1}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}
	})
}

func Test_NoSleepAfterFinalAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := make(chan struct{}, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			return fmt.Errorf("always failing")
		})
		p.OnFailure(func(batch []int, err error) { failed <- struct{}{} })
		p.SetRetries(0)
		p.SetRetryBackoff(time.Minute)

		start := time.Now()
		p.Submit(t.Context(), 1)
		<-failed

		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("OnFailure hooks were delayed by %v after the final attempt", elapsed)
		}
	})
}

func Test_ZeroRetryBackoffDoesNotPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		failed := make(chan error, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			calls.Add(1)
			return fmt.Errorf("always failing")
		})
		p.OnFailure(func(batch []int, err error) { failed <- err })
		p.SetRetries(2)
		p.SetRetryBackoff(0)

		p.Submit(t.Context(), 1)

		if _, panicked := (<-failed).(*PanicError); panicked {
			t.Fatalf("Retrying with zero backoff panicked")
		}
		if calls.Load() != 3 {
			t.Fatalf("Expected 3 calls with zero backoff. Got: %v", calls.Load())
		}
	})
}

func Test_FailureHookReceivesBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := make(chan []int, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			return fmt.Errorf("always failing")
		})
		p.OnFailure(func(batch []int, err error) { failed <- batch })
		p.SetRetries(0)

		p.Submit(t.Context(), 42)

		if batch := <-failed; len(batch) != 1 || batch[0] != 42 {
			t.Fatalf("Expected the failed batch [42]. Got: %v", batch)
		}
	})
}

func Test_WorkerPanicIsRecovered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := make(chan error, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			panic("boom")
		})
		p.OnFailure(func(batch []int, err error) { failed <- err })
		p.SetRetries(0)

		p.Submit(t.Context(), 1)

		panicErr, ok := (<-failed).(*PanicError)
		if !ok {
			t.Fatalf("Expected a *PanicError")
		}
		if panicErr.Value != "boom" {
			t.Fatalf("Expected panic value boom. Got: %v", panicErr.Value)
		}
		if len(panicErr.Stack) == 0 {
			t.Fatalf("Expected the panic stack to be captured")
		}
	})
}

func Test_ShutdownDrainsQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.SetQueueSize(100)
		p.SetBatchSize(7)
		p.SetWorkers(3)

		for i := range 100 {
			p.Submit(t.Context(), i)
		}

		if err := p.Shutdown(t.Context()); err != nil {
			t.Fatalf("Failed to shut down: %v", err)
		}
		if processed.Load() != 100 {
			t.Fatalf("Expected 100 tasks to be processed before shutdown returned. Got: %v", processed.Load())
		}
	})
}

func Test_ClosedPoolRejectsEveryChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var emptyBatches atomic.Int64

		p := newPool(t, func(ctx context.Context, batch []int) error {
			if len(batch) == 0 {
				emptyBatches.Add(1)
			}
			return nil
		})
		p.SetWorkers(2)
		p.Submit(t.Context(), 1)

		if err := p.Shutdown(t.Context()); err != nil {
			t.Fatalf("Failed to shut down: %v", err)
		}

		results := map[string]error{
			"Submit":             p.Submit(t.Context(), 2),
			"TrySubmit":          p.TrySubmit(3),
			"Apply":              p.Apply(DefaultSettings()),
			"SetWorkers":         p.SetWorkers(1),
			"SetQueueSize":       p.SetQueueSize(1),
			"SetBatchSize":       p.SetBatchSize(1),
			"SetBatchLinger":     p.SetBatchLinger(0),
			"SetBatchTimeout":    p.SetBatchTimeout(0),
			"SetRetries":         p.SetRetries(0),
			"SetRetryBackoff":    p.SetRetryBackoff(0),
			"SetRetryBackoffMax": p.SetRetryBackoffMax(0),
			"SetWorker":          p.SetWorker(noopWorker),
			"OnBatch":            p.OnBatch(func([]int) {}),
			"OnSuccess":          p.OnSuccess(func([]int) {}),
			"OnFailure":          p.OnFailure(func([]int, error) {}),
			"OnWorkerStart":      p.OnWorkerStart(func() {}),
			"OnWorkerStop":       p.OnWorkerStop(func() {}),
		}

		for call, err := range results {
			if err != ErrClosed {
				t.Errorf("Expected ErrClosed from %v after shutdown. Got: %v", call, err)
			}
		}

		if err := p.Shutdown(t.Context()); err != nil {
			t.Fatalf("Expected a second shutdown to succeed. Got: %v", err)
		}
		if emptyBatches.Load() != 0 {
			t.Fatalf("Worker was called %v times with an empty batch", emptyBatches.Load())
		}
	})
}

func Test_ShutdownAbortsWhenContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var failed, aborted atomic.Int64
		started := make(chan struct{}, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		})
		p.OnFailure(func(batch []int, err error) {
			failed.Add(int64(len(batch)))
			if err == ErrAborted {
				aborted.Add(int64(len(batch)))
			}
		})
		p.SetQueueSize(10)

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
		synctest.Wait()
		if failed.Load() != 5 {
			t.Fatalf("Expected all 5 tasks to reach the failure hooks. Got: %v", failed.Load())
		}
		if aborted.Load() != 4 {
			t.Fatalf("Expected 4 queued tasks to be reported with ErrAborted. Got: %v", aborted.Load())
		}
	})
}

func Test_ShutdownWithoutWorkersAbortsQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var aborted atomic.Int64

		p := newIdlePool(t, noopWorker)
		p.OnFailure(func(batch []int, err error) {
			if err == ErrAborted {
				aborted.Add(int64(len(batch)))
			}
		})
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

		want := Stats{Submitted: 3, Failed: 3, Aborted: 3}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}
	})
}

func Test_ShutdownLeavesNoGoroutines(t *testing.T) {
	var processed atomic.Int64

	baseline := runtime.NumGoroutine()

	p := newPool(t, countingWorker(&processed))
	p.SetQueueSize(50)
	p.SetBatchSize(4)
	p.SetWorkers(10)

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

func runBatch(t *testing.T, tasks, retries int, worker func(ctx context.Context, batch []int) error) (string, Stats) {
	t.Helper()

	var events []string

	p := newIdlePool(t, func(ctx context.Context, batch []int) error {
		events = append(events, fmt.Sprint("worker ", batch))
		return worker(ctx, batch)
	})
	p.OnSuccess(func(batch []int) { events = append(events, fmt.Sprint("success ", batch)) })
	p.OnFailure(func(batch []int, err error) { events = append(events, fmt.Sprint("failure ", batch, " ", err)) })
	p.SetQueueSize(tasks)
	p.SetBatchSize(tasks)
	p.SetRetries(retries)
	p.SetRetryBackoff(0)

	for i := range tasks {
		p.Submit(t.Context(), i)
	}
	p.SetWorkers(1)
	p.Wait(t.Context())

	return strings.Join(events, ", "), p.Stats()
}

func Test_BlockedSubmitIsReleasedByWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newIdlePool(t, countingWorker(&processed))
		p.Submit(t.Context(), 1)

		result := make(chan error, 1)
		go func() {
			result <- p.Submit(t.Context(), 2)
		}()
		synctest.Wait()

		p.SetWorkers(1)

		if err := <-result; err != nil {
			t.Fatalf("Blocked submitter failed after a worker made room: %v", err)
		}
		p.Wait(t.Context())

		if processed.Load() != 2 {
			t.Fatalf("Expected 2 tasks to be processed. Got: %v", processed.Load())
		}
	})
}

func Test_BlockedSubmitIsReleasedByShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newIdlePool(t, noopWorker)
		p.Submit(t.Context(), 1)

		result := make(chan error, 1)
		go func() {
			result <- p.Submit(t.Context(), 2)
		}()
		synctest.Wait()

		if err := p.Shutdown(t.Context()); err != ErrAborted {
			t.Fatalf("Expected ErrAborted from shutdown without workers. Got: %v", err)
		}
		if err := <-result; err != ErrClosed {
			t.Fatalf("Expected ErrClosed for the blocked submitter. Got: %v", err)
		}
	})
}

func Test_SubmitWithEndedContextIsRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newIdlePool(t, noopWorker)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		if err := p.Submit(ctx, 1); err != context.Canceled {
			t.Fatalf("Expected context.Canceled. Got: %v", err)
		}
		if p.Stats().Submitted != 0 {
			t.Fatalf("Expected nothing to be submitted. Got: %+v", p.Stats())
		}
	})
}

func Test_WaitHonorsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newIdlePool(t, noopWorker)
		p.Submit(t.Context(), 1)

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		start := time.Now()

		if err := p.Wait(ctx); err != context.DeadlineExceeded {
			t.Fatalf("Expected context.DeadlineExceeded. Got: %v", err)
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("Expected Wait to give up after 1s. Got: %v", elapsed)
		}
	})
}

func Test_ConcurrentShutdowns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.SetQueueSize(20)
		p.SetWorkers(3)

		for i := range 20 {
			p.Submit(t.Context(), i)
		}

		results := make(chan error, 5)
		for range 5 {
			go func() {
				results <- p.Shutdown(t.Context())
			}()
		}

		for range 5 {
			if err := <-results; err != nil {
				t.Fatalf("Expected every shutdown to succeed. Got: %v", err)
			}
		}
		if processed.Load() != 20 {
			t.Fatalf("Expected 20 tasks to be processed. Got: %v", processed.Load())
		}
	})
}

func Test_ShutdownFlushesLingeringBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.SetQueueSize(10)
		p.SetBatchSize(5)
		p.SetBatchLinger(time.Minute)

		p.Submit(t.Context(), 1)
		p.Submit(t.Context(), 2)
		synctest.Wait()

		if processed.Load() != 0 {
			t.Fatalf("Expected the partial batch to wait for the linger. Got: %v", processed.Load())
		}

		start := time.Now()

		if err := p.Shutdown(t.Context()); err != nil {
			t.Fatalf("Failed to shut down: %v", err)
		}
		if processed.Load() != 2 || time.Since(start) != 0 {
			t.Fatalf("Expected 2 tasks to be flushed at once. Got: %v after %v", processed.Load(), time.Since(start))
		}
	})
}

func Test_ShutdownOfPausedEmptyPool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newIdlePool(t, noopWorker)

		if err := p.Shutdown(t.Context()); err != nil {
			t.Fatalf("Expected a paused pool with an empty queue to shut down. Got: %v", err)
		}
	})
}

func Test_ShutdownAfterAbortedShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(t, func(ctx context.Context, batch []int) error {
			<-ctx.Done()
			return ctx.Err()
		})
		p.Submit(t.Context(), 1)
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		if err := p.Shutdown(ctx); err != context.DeadlineExceeded {
			t.Fatalf("Expected context.DeadlineExceeded. Got: %v", err)
		}
		synctest.Wait()

		if err := p.Shutdown(t.Context()); err != nil {
			t.Fatalf("Expected a later shutdown to succeed. Got: %v", err)
		}

		want := Stats{Submitted: 1, Failed: 1}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}
	})
}

func Test_ZeroLingerProcessesPartialBatchAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.SetQueueSize(10)
		p.SetBatchSize(5)
		p.SetBatchLinger(0)

		start := time.Now()
		p.Submit(t.Context(), 1)
		p.Submit(t.Context(), 2)
		p.Wait(t.Context())

		if processed.Load() != 2 || time.Since(start) != 0 {
			t.Fatalf("Expected 2 tasks to be processed at once. Got: %v after %v", processed.Load(), time.Since(start))
		}
	})
}

func Test_FullQueueFlushesPartialBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var batches, processed atomic.Int64

		p := newPool(t, func(ctx context.Context, batch []int) error {
			batches.Add(1)
			processed.Add(int64(len(batch)))
			return nil
		})
		p.SetQueueSize(3)
		p.SetBatchSize(10)
		p.SetBatchLinger(time.Minute)
		synctest.Wait()

		for i := range 3 {
			p.TrySubmit(i)
		}
		synctest.Wait()

		if batches.Load() != 1 || processed.Load() != 3 {
			t.Fatalf("Expected 1 batch of 3 once the queue was full. Got: %v batches, %v tasks", batches.Load(), processed.Load())
		}
	})
}

func Test_ShrinkingBatchSizeFlushesLingeringTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.SetQueueSize(10)
		p.SetBatchSize(5)
		p.SetBatchLinger(time.Minute)

		p.Submit(t.Context(), 1)
		p.Submit(t.Context(), 2)
		synctest.Wait()

		if processed.Load() != 0 {
			t.Fatalf("Expected the partial batch to wait for the linger. Got: %v", processed.Load())
		}

		p.SetBatchSize(2)
		synctest.Wait()

		if processed.Load() != 2 {
			t.Fatalf("Expected 2 tasks once they made a full batch. Got: %v", processed.Load())
		}
	})
}

func Test_LingerStartsWithFirstTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var batches, processed atomic.Int64

		p := newPool(t, func(ctx context.Context, batch []int) error {
			batches.Add(1)
			processed.Add(int64(len(batch)))
			return nil
		})
		p.SetQueueSize(10)
		p.SetBatchSize(5)
		p.SetBatchLinger(20 * time.Millisecond)
		synctest.Wait()

		p.Submit(t.Context(), 1)
		time.Sleep(15 * time.Millisecond)
		p.Submit(t.Context(), 2)
		synctest.Wait()

		if processed.Load() != 0 {
			t.Fatalf("Expected nothing to be processed after 15ms. Got: %v", processed.Load())
		}

		time.Sleep(5 * time.Millisecond)
		synctest.Wait()

		if batches.Load() != 1 || processed.Load() != 2 {
			t.Fatalf("Expected 1 batch of 2 after 20ms. Got: %v batches, %v tasks", batches.Load(), processed.Load())
		}
	})
}

func Test_RetiredLingeringWorkerHandsOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int64

		p := newPool(t, countingWorker(&processed))
		p.SetWorkers(2)
		p.SetQueueSize(10)
		p.SetBatchSize(5)
		p.SetBatchLinger(20 * time.Millisecond)
		synctest.Wait()

		p.Submit(t.Context(), 1)
		synctest.Wait()

		p.SetWorkers(1)
		time.Sleep(40 * time.Millisecond)
		synctest.Wait()

		if processed.Load() != 1 {
			t.Fatalf("Expected the task to be processed by the remaining worker. Got: %v", processed.Load())
		}
	})
}

func Test_EveryWaitingWorkerGetsWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})

		p := newPool(t, func(ctx context.Context, batch []int) error {
			<-release
			return nil
		})
		defer close(release)

		p.SetWorkers(3)
		p.SetQueueSize(10)
		p.SetBatchSize(2)
		p.SetBatchLinger(time.Minute)
		synctest.Wait()

		for i := range 6 {
			p.TrySubmit(i)
		}
		synctest.Wait()

		want := Stats{Submitted: 6, InFlight: 6, Workers: 3}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}
	})
}

func Test_RetrySettingsAreReadBetweenAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		gate := make(chan struct{})
		failed := make(chan struct{}, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			calls.Add(1)
			<-gate
			return fmt.Errorf("always failing")
		})
		p.OnFailure(func(batch []int, err error) { failed <- struct{}{} })
		p.SetRetries(3)
		p.SetRetryBackoff(0)

		p.Submit(t.Context(), 1)
		synctest.Wait()

		p.SetRetries(0)
		close(gate)
		<-failed

		if calls.Load() != 1 {
			t.Fatalf("Expected no retry after retries were set to 0. Got: %v calls", calls.Load())
		}
	})
}

func Test_ShutdownCutsRetriesShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		failed := make(chan error, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			calls.Add(1)
			return fmt.Errorf("always failing")
		})
		p.OnFailure(func(batch []int, err error) { failed <- err })
		p.SetRetries(1000)
		p.SetRetryBackoff(time.Hour)
		p.SetRetryBackoffMax(0)

		p.Submit(t.Context(), 1)
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		if err := p.Shutdown(ctx); err != context.DeadlineExceeded {
			t.Fatalf("Expected context.DeadlineExceeded. Got: %v", err)
		}
		if err := <-failed; err == nil || err.Error() != "always failing" {
			t.Fatalf("Expected the task to fail with the worker's error. Got: %v", err)
		}
		if calls.Load() >= 1000 {
			t.Fatalf("Expected the retries to be cut short. Got: %v calls", calls.Load())
		}
	})
}

func Test_PermanentErrorOnRetryStopsRetrying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		failed := make(chan error, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			if calls.Add(1) == 1 {
				return fmt.Errorf("try again")
			}
			return Permanent(fmt.Errorf("bad input"))
		})
		p.OnFailure(func(batch []int, err error) { failed <- err })
		p.SetRetries(5)
		p.SetRetryBackoff(0)

		p.Submit(t.Context(), 1)

		if err := <-failed; !errors.Is(err, ErrPermanent) {
			t.Fatalf("Expected a permanent error. Got: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("Expected 2 calls. Got: %v", calls.Load())
		}
	})
}

func Test_TaskErrorsExhaustRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events, stats := runBatch(t, 3, 2, func(ctx context.Context, batch []int) error {
			failed := TaskErrors{}
			for i, task := range batch {
				if task == 1 {
					failed[i] = fmt.Errorf("task failed")
				}
			}
			return failed
		})

		want := "worker [0 1 2], success [0 2], worker [1], worker [1], failure [1] task failed"
		if events != want {
			t.Fatalf("Expected: %v. Got: %v", want, events)
		}
		if stats.Succeeded != 2 || stats.Failed != 1 || stats.Retries != 2 {
			t.Fatalf("Expected 2 succeeded, 1 failed, 2 retries. Got: %+v", stats)
		}
	})
}

func Test_TaskErrorsIndexesFollowTheRetriedBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempt := 0

		events, _ := runBatch(t, 5, 2, func(ctx context.Context, batch []int) error {
			attempt++
			switch attempt {
			case 1:
				return TaskErrors{1: fmt.Errorf("try again"), 3: fmt.Errorf("try again")}
			case 2:
				return TaskErrors{1: fmt.Errorf("try again")}
			}
			return nil
		})

		want := "worker [0 1 2 3 4], success [0 2 4], worker [1 3], success [1], worker [3], success [3]"
		if events != want {
			t.Fatalf("Expected: %v. Got: %v", want, events)
		}
	})
}

func Test_PlainErrorOnRetryFailsRemainingTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempt := 0

		events, _ := runBatch(t, 3, 1, func(ctx context.Context, batch []int) error {
			attempt++
			if attempt == 1 {
				return TaskErrors{1: fmt.Errorf("try again")}
			}
			return fmt.Errorf("down")
		})

		want := "worker [0 1 2], success [0 2], worker [1], failure [1] down"
		if events != want {
			t.Fatalf("Expected: %v. Got: %v", want, events)
		}
	})
}

func Test_PanicOnRetryIsRecovered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempt := 0

		events, stats := runBatch(t, 1, 1, func(ctx context.Context, batch []int) error {
			attempt++
			if attempt == 1 {
				return TaskErrors{0: fmt.Errorf("try again")}
			}
			panic("boom")
		})

		want := "worker [0], worker [0], failure [0] laborunion: worker panicked: boom"
		if events != want {
			t.Fatalf("Expected: %v. Got: %v", want, events)
		}
		if stats.Panics != 1 || stats.Failed != 1 {
			t.Fatalf("Expected 1 panic and 1 failed task. Got: %+v", stats)
		}
	})
}

func Test_EmptyTaskErrorsIsSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events, _ := runBatch(t, 2, 3, func(ctx context.Context, batch []int) error {
			return TaskErrors{}
		})

		want := "worker [0 1], success [0 1]"
		if events != want {
			t.Fatalf("Expected: %v. Got: %v", want, events)
		}
	})
}

func Test_WrappedTaskErrorsFailTheWholeBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events, _ := runBatch(t, 2, 0, func(ctx context.Context, batch []int) error {
			return fmt.Errorf("wrapped: %w", TaskErrors{0: fmt.Errorf("task failed")})
		})

		want := "worker [0 1], failure [0 1] wrapped: laborunion: 1 tasks failed"
		if events != want {
			t.Fatalf("Expected: %v. Got: %v", want, events)
		}
	})
}

func Test_TimedOutAttemptCanSucceedOnRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64

		p := newPool(t, func(ctx context.Context, batch []int) error {
			if calls.Add(1) == 1 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		})
		p.SetBatchTimeout(time.Second)
		p.SetRetries(1)
		p.SetRetryBackoff(0)

		start := time.Now()
		p.Submit(t.Context(), 1)
		p.Wait(t.Context())

		want := Stats{Submitted: 1, Succeeded: 1, Retries: 1, Timeouts: 1, Workers: 1}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("Expected the first attempt to take 1s. Got: %v", elapsed)
		}
	})
}

func Test_BatchKeepsTimeoutItStartedWith(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := make(chan error, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			<-ctx.Done()
			return ctx.Err()
		})
		p.OnFailure(func(batch []int, err error) { failed <- err })
		p.SetBatchTimeout(time.Second)
		p.SetRetries(0)

		start := time.Now()
		p.Submit(t.Context(), 1)
		synctest.Wait()

		p.SetBatchTimeout(time.Hour)

		if err := <-failed; err != context.DeadlineExceeded {
			t.Fatalf("Expected context.DeadlineExceeded. Got: %v", err)
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("Expected the batch to keep its 1s timeout. Got: %v", elapsed)
		}
	})
}

func Test_ShutdownAbortIsNotATimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := make(chan error, 1)

		p := newPool(t, func(ctx context.Context, batch []int) error {
			<-ctx.Done()
			return ctx.Err()
		})
		p.OnFailure(func(batch []int, err error) { failed <- err })
		p.SetBatchTimeout(time.Hour)

		p.Submit(t.Context(), 1)
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		p.Shutdown(ctx)

		if err := <-failed; err != context.Canceled {
			t.Fatalf("Expected context.Canceled. Got: %v", err)
		}
		synctest.Wait()

		want := Stats{Submitted: 1, Failed: 1}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}
	})
}

func Test_NoTimeoutByDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPool(t, func(ctx context.Context, batch []int) error {
			time.Sleep(24 * time.Hour)
			return ctx.Err()
		})

		p.Submit(t.Context(), 1)
		p.Wait(t.Context())

		want := Stats{Submitted: 1, Succeeded: 1, Workers: 1}
		if p.Stats() != want {
			t.Fatalf("Expected %+v. Got: %+v", want, p.Stats())
		}
	})
}

func Test_HookRegisteredDuringBatchSeesOnlyLaterBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var seen atomic.Int64
		gate := make(chan struct{})

		p := newPool(t, func(ctx context.Context, batch []int) error {
			<-gate
			return nil
		})

		p.Submit(t.Context(), 1)
		synctest.Wait()

		p.OnSuccess(func(batch []int) { seen.Add(1) })
		close(gate)
		p.Wait(t.Context())

		if seen.Load() != 0 {
			t.Fatalf("Expected the hook not to see the batch that had already started. Got: %v", seen.Load())
		}

		p.Submit(t.Context(), 2)
		p.Wait(t.Context())

		if seen.Load() != 1 {
			t.Fatalf("Expected the hook to see the next batch. Got: %v", seen.Load())
		}
	})
}

func Test_FailureHooksRunInRegistrationOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var order []string

		p := newPool(t, func(ctx context.Context, batch []int) error {
			return fmt.Errorf("always failing")
		})
		p.OnFailure(func(batch []int, err error) { order = append(order, "failure 1") })
		p.OnFailure(func(batch []int, err error) { order = append(order, "failure 2") })
		p.SetRetries(0)

		p.Submit(t.Context(), 1)
		p.Wait(t.Context())

		if got := strings.Join(order, ", "); got != "failure 1, failure 2" {
			t.Fatalf("Expected hooks to run in registration order. Got: %v", got)
		}
	})
}

func Test_WorkerStopHooksRunOnShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped atomic.Int64

		p := newPool(t, noopWorker)
		p.OnWorkerStop(func() { stopped.Add(1) })
		p.SetWorkers(3)

		if err := p.Shutdown(t.Context()); err != nil {
			t.Fatalf("Failed to shut down: %v", err)
		}
		if stopped.Load() != 3 {
			t.Fatalf("Expected 3 workers to stop. Got: %v", stopped.Load())
		}
	})
}

func Test_CancelledSubmitterPassesItsSlotOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})

		p := newPool(t, func(ctx context.Context, batch []int) error {
			<-gate
			return nil
		})
		p.Submit(t.Context(), 1)
		synctest.Wait()
		p.Submit(t.Context(), 2)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cancelled := make(chan error, 1)
		go func() {
			cancelled <- p.Submit(ctx, 3)
		}()
		synctest.Wait()

		waiting := make(chan error, 1)
		go func() {
			waiting <- p.Submit(t.Context(), 4)
		}()
		synctest.Wait()

		cancel()
		close(gate)

		if err := <-waiting; err != nil {
			t.Fatalf("Expected the waiting submitter to get the free slot. Got: %v", err)
		}
		if err := <-cancelled; err != nil && err != context.Canceled {
			t.Fatalf("Expected nil or context.Canceled for the cancelled submitter. Got: %v", err)
		}
	})
}
