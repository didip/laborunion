package laborunion

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type chaosKind int

const (
	chaosOK chaosKind = iota
	chaosBatchError
	chaosBatchPermanent
	chaosPanic
	chaosTaskError
	chaosTaskErrorOnce
	chaosTaskPermanent
	chaosSlow
	chaosStuck
	chaosKinds
)

type chaosTask struct {
	id   int
	kind chaosKind
}

type chaos struct {
	slow time.Duration

	mu           sync.Mutex
	outcomes     map[int]int
	attempted    map[int]bool
	emptyBatches int
}

func newChaos(slow time.Duration) *chaos {
	return &chaos{slow: slow, outcomes: make(map[int]int), attempted: make(map[int]bool)}
}

func (c *chaos) firstAttempt(id int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	first := !c.attempted[id]
	c.attempted[id] = true
	return first
}

func (c *chaos) worker(ctx context.Context, batch []chaosTask) error {
	if len(batch) == 0 {
		c.mu.Lock()
		c.emptyBatches++
		c.mu.Unlock()
		return nil
	}

	failed := TaskErrors{}

	for i, task := range batch {
		switch task.kind {
		case chaosBatchError:
			return errors.New("batch failed")
		case chaosBatchPermanent:
			return Permanent(errors.New("batch failed for good"))
		case chaosPanic:
			panic("batch panicked")
		case chaosTaskError:
			failed[i] = errors.New("task failed")
		case chaosTaskErrorOnce:
			if c.firstAttempt(task.id) {
				failed[i] = errors.New("task failed once")
			}
		case chaosTaskPermanent:
			failed[i] = Permanent(errors.New("task failed for good"))
		case chaosSlow:
			timer := time.NewTimer(c.slow)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		case chaosStuck:
			time.Sleep(c.slow)
		}
	}

	return failed
}

func (c *chaos) record(batch []chaosTask) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, task := range batch {
		c.outcomes[task.id]++
	}
}

func (c *chaos) watch(p *Pool[chaosTask]) {
	p.OnSuccess(c.record)
	p.OnFailure(func(batch []chaosTask, err error) { c.record(batch) })
}

func (c *chaos) check(t *testing.T, label string, accepted int64, stats Stats) {
	t.Helper()

	c.mu.Lock()
	defer c.mu.Unlock()

	if int64(len(c.outcomes)) != accepted {
		t.Fatalf("%v: expected %v tasks to have an outcome. Got: %v", label, accepted, len(c.outcomes))
	}
	for id, count := range c.outcomes {
		if count != 1 {
			t.Fatalf("%v: expected task %v to have exactly 1 outcome. Got: %v", label, id, count)
		}
	}
	if c.emptyBatches != 0 {
		t.Fatalf("%v: worker was called %v times with an empty batch", label, c.emptyBatches)
	}

	if stats.Submitted != accepted || stats.Succeeded+stats.Failed != accepted {
		t.Fatalf("%v: expected stats to account for %v tasks. Got: %+v", label, accepted, stats)
	}
	if stats.Queued != 0 || stats.InFlight != 0 || stats.Workers != 0 || stats.Overdue != 0 {
		t.Fatalf("%v: expected nothing left after shutdown. Got: %+v", label, stats)
	}
}

func checkRunningStats(t *testing.T, label string, stats Stats) {
	t.Helper()

	if stats.Submitted != stats.Succeeded+stats.Failed+int64(stats.Queued)+int64(stats.InFlight) {
		t.Fatalf("%v: expected submitted = succeeded + failed + queued + in flight. Got: %+v", label, stats)
	}
	if stats.Queued < 0 || stats.InFlight < 0 || stats.Workers < 0 || stats.Overdue < 0 || stats.Aborted > stats.Failed {
		t.Fatalf("%v: stats are out of range. Got: %+v", label, stats)
	}
}

func runModel(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, seed))
	name := fmt.Sprintf("seed %d", seed)

	c := newChaos(time.Duration(rng.IntN(300)) * time.Millisecond)
	p := newPool(t, c.worker)
	c.watch(p)

	var accepted int64
	nextID := 0

	randomTask := func() chaosTask {
		nextID++
		if rng.IntN(2) == 0 {
			return chaosTask{id: nextID}
		}
		return chaosTask{id: nextID, kind: chaosKind(rng.IntN(int(chaosKinds)))}
	}

	for range 150 {
		switch rng.IntN(14) {
		case 0, 1, 2, 3:
			ctx, cancel := context.WithTimeout(t.Context(), time.Duration(rng.IntN(20))*time.Millisecond)
			if p.Submit(ctx, randomTask()) == nil {
				accepted++
			}
			cancel()
		case 4, 5:
			if p.TrySubmit(randomTask()) == nil {
				accepted++
			}
		case 6:
			p.SetWorkers(rng.IntN(5))
		case 7:
			p.SetQueueSize(1 + rng.IntN(8))
		case 8:
			p.SetBatchSize(1 + rng.IntN(5))
		case 9:
			p.SetBatchLinger(time.Duration(rng.IntN(30)) * time.Millisecond)
		case 10:
			p.SetBatchTimeout(time.Duration(rng.IntN(3)) * 100 * time.Millisecond)
		case 11:
			p.SetRetries(rng.IntN(3))
			p.SetRetryBackoff(time.Duration(rng.IntN(5)) * time.Millisecond)
		case 12:
			p.SetWorker(c.worker)
		case 13:
			time.Sleep(time.Duration(rng.IntN(50)) * time.Millisecond)
		}

		checkRunningStats(t, name, p.Stats())
	}

	p.SetWorkers(rng.IntN(4))

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rng.IntN(3))*time.Second)
	err := p.Shutdown(ctx)
	cancel()

	if err != nil && err != ErrAborted && err != context.DeadlineExceeded {
		t.Fatalf("%v: unexpected error from shutdown: %v", name, err)
	}

	time.Sleep(time.Minute)
	synctest.Wait()

	c.check(t, name, accepted, p.Stats())
}

func Test_ModelRandomOperations(t *testing.T) {
	for seed := range uint64(2000) {
		synctest.Test(t, func(t *testing.T) { runModel(t, seed) })

		if t.Failed() {
			return
		}
	}
}

func Test_StressEveryAcceptedTaskHasOneOutcome(t *testing.T) {
	c := newChaos(10 * time.Millisecond)
	p := newPool(t, c.worker)
	c.watch(p)

	p.SetRetries(1)
	p.SetRetryBackoff(0)
	p.SetQueueSize(16)
	p.SetBatchLinger(time.Millisecond)
	p.SetBatchTimeout(5 * time.Millisecond)
	p.SetWorkers(4)

	kindOf := func(id int) chaosKind {
		switch {
		case id%101 == 0:
			return chaosSlow
		case id%103 == 0:
			return chaosStuck
		case id%17 == 0:
			return chaosBatchPermanent
		case id%13 == 0:
			return chaosTaskPermanent
		case id%11 == 0:
			return chaosTaskErrorOnce
		case id%7 == 0:
			return chaosPanic
		case id%5 == 0:
			return chaosTaskError
		case id%3 == 0:
			return chaosBatchError
		}
		return chaosOK
	}

	var nextID, accepted atomic.Int64
	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			for {
				id := int(nextID.Add(1))
				if err := p.Submit(t.Context(), chaosTask{id: id, kind: kindOf(id)}); err != nil {
					return
				}
				accepted.Add(1)
			}
		})
	}

	for range 2 {
		wg.Go(func() {
			for {
				id := int(nextID.Add(1))

				switch p.TrySubmit(chaosTask{id: id, kind: kindOf(id)}) {
				case nil:
					accepted.Add(1)
				case ErrClosed:
					return
				default:
					runtime.Gosched()
				}
			}
		})
	}

	wg.Go(func() {
		for i := 0; ; i++ {
			if err := p.SetWorkers(1 + i%8); err != nil {
				return
			}
			p.SetBatchSize(1 + i%10)
			p.SetQueueSize(1 + i%50)
			p.SetBatchTimeout(time.Duration(i%3) * 5 * time.Millisecond)
			checkRunningStats(t, "stress", p.Stats())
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

	c.check(t, "stress", accepted.Load(), p.Stats())
}

func FuzzTaskErrorsSettle(f *testing.F) {
	f.Add(uint8(3), []byte{0, 2})
	f.Add(uint8(4), []byte{1, 1, 3, 0})
	f.Add(uint8(1), []byte{200})
	f.Add(uint8(0), []byte{})
	f.Add(uint8(5), []byte{})

	f.Fuzz(func(t *testing.T, size uint8, raw []byte) {
		batch := make([]int, size%32)
		for i := range batch {
			batch[i] = i
		}

		taskErrs := TaskErrors{}
		for n, b := range raw {
			switch n % 4 {
			case 0, 1:
				taskErrs[int(int8(b))] = errors.New("try again")
			case 2:
				taskErrs[int(int8(b))] = Permanent(errors.New("bad input"))
			case 3:
				taskErrs[int(int8(b))] = nil
			}
		}

		outcomes := make(map[int]int)
		count := func(tasks []int) {
			for _, task := range tasks {
				outcomes[task]++
			}
		}

		j := &job[int]{
			batch:     batch,
			onSuccess: []func([]int){count},
			onFailure: []func([]int, error){func(tasks []int, err error) { count(tasks) }},
		}

		retry, errs := j.settle(batch, taskErrs)
		count(retry)

		if len(retry) != len(errs) {
			t.Fatalf("Expected one error per task to retry. Got: %v tasks, %v errors", len(retry), len(errs))
		}
		if j.succeeded+j.failed+len(retry) != len(batch) {
			t.Fatalf("Expected %v tasks to be accounted for. Got: %v succeeded, %v failed, %v to retry", len(batch), j.succeeded, j.failed, len(retry))
		}
		for _, task := range batch {
			if outcomes[task] != 1 {
				t.Fatalf("Expected task %v to be handled once. Got: %v", task, outcomes[task])
			}
		}
		if len(taskErrs) > 0 && taskErrs.check(len(batch)) != nil && j.failed != len(batch) {
			t.Fatalf("Expected invalid task errors to fail the whole batch. Got: %v failed of %v", j.failed, len(batch))
		}
	})
}
