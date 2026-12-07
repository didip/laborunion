package laborunion

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"time"
)

// Pool is a worker pool. Every task accepted by Submit or TrySubmit ends in
// exactly one call of either the success hooks or the failure hooks.
type Pool[T any] struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu    sync.Mutex
	work  *sync.Cond
	space *sync.Cond
	idle  *sync.Cond

	worker   func(ctx context.Context, batch []T) error
	settings Settings

	onBatch       []func(batch []T)
	onSuccess     []func(batch []T)
	onFailure     []func(batch []T, err error)
	onWorkerStart []func()
	onWorkerStop  []func()

	queue    []T
	inFlight int
	overdue  int
	stats    Stats

	running int
	live    int

	closed  bool
	aborted bool
}

// New creates a pool that processes batches of tasks with the worker function.
// The pool runs with DefaultSettings.
func New[T any](worker func(ctx context.Context, batch []T) error) (*Pool[T], error) {
	if worker == nil {
		return nil, fmt.Errorf("%w: worker function must not be nil", ErrInvalid)
	}

	ctx, cancel := context.WithCancel(context.Background())

	p := &Pool[T]{
		ctx:      ctx,
		cancel:   cancel,
		worker:   worker,
		settings: DefaultSettings(),
	}
	p.work = sync.NewCond(&p.mu)
	p.space = sync.NewCond(&p.mu)
	p.idle = sync.NewCond(&p.mu)

	p.mu.Lock()
	p.scale()
	p.mu.Unlock()

	return p, nil
}

// Submit queues a task. It blocks while the queue is full.
// It returns ErrClosed after Shutdown, or the context's error if ctx ends first.
func (p *Pool[T]) Submit(ctx context.Context, task T) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	watching := false

	for {
		if p.closed {
			return ErrClosed
		}
		if len(p.queue) < p.settings.QueueSize {
			if err := ctx.Err(); err != nil {
				p.space.Signal()
				return err
			}
			p.queue = append(p.queue, task)
			p.stats.Submitted++
			p.submitted()
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !watching {
			stop := context.AfterFunc(ctx, p.wakeSpace)
			defer stop()
			watching = true
		}
		p.space.Wait()
	}
}

// TrySubmit queues a task without blocking.
// It returns ErrClosed after Shutdown, or ErrFull if the queue has no room.
func (p *Pool[T]) TrySubmit(task T) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return ErrClosed
	}
	if len(p.queue) >= p.settings.QueueSize {
		return ErrFull
	}

	p.queue = append(p.queue, task)
	p.stats.Submitted++
	p.submitted()
	return nil
}

// Wait blocks until the queue is empty and no batch is being processed.
// The pool remains usable afterwards.
func (p *Pool[T]) Wait(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	watching := false

	for {
		if len(p.queue) == 0 && p.inFlight == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !watching {
			stop := context.AfterFunc(ctx, p.wakeIdle)
			defer stop()
			watching = true
		}
		p.idle.Wait()
	}
}

// Shutdown stops accepting tasks, lets the workers drain the queue, and returns nil
// once every worker has exited.
//
// If ctx ends first, the context passed to the worker function is cancelled, tasks
// still queued are reported to the failure hooks with ErrAborted, and the
// context's error is returned. If no worker is left to drain the queue, the queued
// tasks are reported the same way and ErrAborted is returned.
func (p *Pool[T]) Shutdown(ctx context.Context) error {
	p.mu.Lock()

	p.closed = true
	p.wakeAll()

	stop := context.AfterFunc(ctx, p.wakeIdle)
	defer stop()

	for p.live > 0 && ctx.Err() == nil {
		p.idle.Wait()
	}

	drained := p.live == 0
	leftover := p.queue
	onFailure := p.onFailure
	p.queue = nil
	p.stats.Failed += int64(len(leftover))
	p.stats.Aborted += int64(len(leftover))
	p.aborted = true
	p.cancel()
	p.wakeAll()

	p.mu.Unlock()

	if len(leftover) > 0 {
		for _, f := range onFailure {
			f(leftover, ErrAborted)
		}
	}

	if !drained {
		return ctx.Err()
	}
	if len(leftover) > 0 {
		return ErrAborted
	}
	return nil
}

// Apply replaces every setting at once. Either all values are applied or,
// if any of them is invalid, none are.
func (p *Pool[T]) Apply(s Settings) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.apply(s)
}

// Settings returns the settings the pool is currently running with.
func (p *Pool[T]) Settings() Settings {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.settings
}

// SetWorkers sets the number of workers. Extra workers start immediately;
// surplus workers stop after finishing the batch they are working on.
func (p *Pool[T]) SetWorkers(n int) error {
	return p.update(func(s *Settings) { s.Workers = n })
}

// SetQueueSize sets how many tasks can wait in the queue before Submit blocks.
// Shrinking below the current backlog does not drop tasks.
func (p *Pool[T]) SetQueueSize(n int) error {
	return p.update(func(s *Settings) { s.QueueSize = n })
}

// SetBatchSize sets the maximum number of tasks handed to the worker function at once.
func (p *Pool[T]) SetBatchSize(n int) error {
	return p.update(func(s *Settings) { s.BatchSize = n })
}

// SetBatchLinger sets how long a worker waits for a batch to fill up before
// processing a partial one. Zero means partial batches are processed immediately.
func (p *Pool[T]) SetBatchLinger(d time.Duration) error {
	return p.update(func(s *Settings) { s.BatchLinger = d })
}

// SetBatchTimeout sets how long one attempt of a batch may take before the
// context passed to the worker function is cancelled. Zero means no limit.
// A batch that already started keeps the timeout it started with.
func (p *Pool[T]) SetBatchTimeout(d time.Duration) error {
	return p.update(func(s *Settings) { s.BatchTimeout = d })
}

// SetRetries sets how many additional attempts a failed batch gets.
func (p *Pool[T]) SetRetries(n int) error {
	return p.update(func(s *Settings) { s.Retries = n })
}

// SetRetryBackoff sets the upper bound of the randomized sleep before the
// first retry. Zero means no sleep.
func (p *Pool[T]) SetRetryBackoff(d time.Duration) error {
	return p.update(func(s *Settings) { s.RetryBackoff = d })
}

// SetRetryBackoffMax sets how far the upper bound of the sleep may grow as it
// doubles with every further retry. Zero means the bound does not grow.
func (p *Pool[T]) SetRetryBackoffMax(d time.Duration) error {
	return p.update(func(s *Settings) { s.RetryBackoffMax = d })
}

// SetWorker replaces the worker function. A batch that already started keeps
// the function it started with, including for its retries.
func (p *Pool[T]) SetWorker(worker func(ctx context.Context, batch []T) error) error {
	if worker == nil {
		return fmt.Errorf("%w: worker function must not be nil", ErrInvalid)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return ErrClosed
	}

	p.worker = worker
	return nil
}

// OnBatch registers a hook to be executed right before a batch is handed to the worker function.
func (p *Pool[T]) OnBatch(f func(batch []T)) error {
	if f == nil {
		return errNilHook()
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return ErrClosed
	}

	p.onBatch = append(p.onBatch, f)
	return nil
}

// OnSuccess registers a hook to be executed with the tasks that succeeded.
func (p *Pool[T]) OnSuccess(f func(batch []T)) error {
	if f == nil {
		return errNilHook()
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return ErrClosed
	}

	p.onSuccess = append(p.onSuccess, f)
	return nil
}

// OnFailure registers a hook to be executed with the tasks that failed for
// good, and the error they failed with.
func (p *Pool[T]) OnFailure(f func(batch []T, err error)) error {
	if f == nil {
		return errNilHook()
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return ErrClosed
	}

	p.onFailure = append(p.onFailure, f)
	return nil
}

// OnWorkerStart registers a hook to be executed when a worker starts.
func (p *Pool[T]) OnWorkerStart(f func()) error {
	if f == nil {
		return errNilHook()
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return ErrClosed
	}

	p.onWorkerStart = append(p.onWorkerStart, f)
	return nil
}

// OnWorkerStop registers a hook to be executed when a worker stops.
func (p *Pool[T]) OnWorkerStop(f func()) error {
	if f == nil {
		return errNilHook()
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return ErrClosed
	}

	p.onWorkerStop = append(p.onWorkerStop, f)
	return nil
}

// Stats returns a snapshot of what the pool has done and is doing.
// A batch is counted when it finishes, after its hooks have run.
func (p *Pool[T]) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()

	s := p.stats
	s.Queued = len(p.queue)
	s.InFlight = p.inFlight
	s.Workers = p.live
	s.Overdue = p.overdue

	return s
}

func errNilHook() error {
	return fmt.Errorf("%w: hook must not be nil", ErrInvalid)
}

func (p *Pool[T]) update(change func(*Settings)) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	s := p.settings
	change(&s)

	return p.apply(s)
}

func (p *Pool[T]) apply(s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if p.closed {
		return ErrClosed
	}

	p.settings = s
	p.scale()
	p.wakeAll()

	return nil
}

func (p *Pool[T]) scale() {
	for p.running < p.settings.Workers {
		p.running++
		p.live++
		go p.run(p.onWorkerStart)
	}
}

func (p *Pool[T]) submitted() {
	n := len(p.queue)
	if n == 1 || n >= p.settings.BatchSize || n >= p.settings.QueueSize || p.settings.BatchLinger <= 0 {
		p.work.Signal()
	}
}

func (p *Pool[T]) handOver() {
	if len(p.queue) > 0 {
		p.work.Signal()
	}
}

func (p *Pool[T]) wakeAll() {
	p.work.Broadcast()
	p.space.Broadcast()
	p.idle.Broadcast()
}

func (p *Pool[T]) wakeWork() {
	p.mu.Lock()
	p.work.Broadcast()
	p.mu.Unlock()
}

func (p *Pool[T]) wakeSpace() {
	p.mu.Lock()
	p.space.Broadcast()
	p.mu.Unlock()
}

func (p *Pool[T]) wakeIdle() {
	p.mu.Lock()
	p.idle.Broadcast()
	p.mu.Unlock()
}

type job[T any] struct {
	batch     []T
	worker    func(ctx context.Context, batch []T) error
	onBatch   []func(batch []T)
	onSuccess []func(batch []T)
	onFailure []func(batch []T, err error)
	timeout   time.Duration

	succeeded int
	failed    int
	retries   int
	panics    int
	timeouts  int
}

func (p *Pool[T]) run(onWorkerStart []func()) {
	for _, f := range onWorkerStart {
		f()
	}

	p.mu.Lock()

	for {
		j, ok := p.next()
		if !ok {
			break
		}

		p.mu.Unlock()
		p.process(&j)
		p.mu.Lock()

		p.stats.Succeeded += int64(j.succeeded)
		p.stats.Failed += int64(j.failed)
		p.stats.Retries += int64(j.retries)
		p.stats.Panics += int64(j.panics)
		p.stats.Timeouts += int64(j.timeouts)
		p.inFlight -= len(j.batch)
		if len(p.queue) == 0 && p.inFlight == 0 {
			p.idle.Broadcast()
		}
	}

	onWorkerStop := p.onWorkerStop
	p.mu.Unlock()

	for _, f := range onWorkerStop {
		f()
	}

	p.mu.Lock()
	p.live--
	p.idle.Broadcast()
	p.mu.Unlock()
}

func (p *Pool[T]) next() (job[T], bool) {
	var deadline time.Time
	var timer *time.Timer

	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		deadline = time.Time{}
	}
	defer stopTimer()

	for {
		if p.aborted || p.running > p.settings.Workers {
			p.running--
			p.handOver()
			return job[T]{}, false
		}

		n := len(p.queue)

		if n == 0 {
			if p.closed {
				p.running--
				return job[T]{}, false
			}
			stopTimer()
			p.work.Wait()
			continue
		}

		if n >= p.settings.BatchSize || n >= p.settings.QueueSize || p.closed || p.settings.BatchLinger <= 0 {
			return p.take(), true
		}

		if deadline.IsZero() {
			deadline = time.Now().Add(p.settings.BatchLinger)
			timer = time.AfterFunc(p.settings.BatchLinger, p.wakeWork)
		} else if !time.Now().Before(deadline) {
			return p.take(), true
		}

		p.work.Wait()
	}
}

func (p *Pool[T]) take() job[T] {
	n := min(len(p.queue), p.settings.BatchSize)

	batch := make([]T, n)
	copy(batch, p.queue)
	clear(p.queue[:n])
	p.queue = p.queue[n:]

	p.inFlight += n

	if n > 16 {
		p.space.Broadcast()
	} else {
		for range n {
			p.space.Signal()
		}
	}
	p.handOver()

	return job[T]{
		batch:     batch,
		worker:    p.worker,
		onBatch:   p.onBatch,
		onSuccess: p.onSuccess,
		onFailure: p.onFailure,
		timeout:   p.settings.BatchTimeout,
	}
}

func (p *Pool[T]) process(j *job[T]) {
	for _, f := range j.onBatch {
		f(j.batch)
	}

	pending := j.batch

	for attempt := 0; ; attempt++ {
		retry, errs := j.settle(pending, p.attempt(j, pending))
		if len(retry) == 0 {
			return
		}

		p.mu.Lock()
		s := p.settings
		p.mu.Unlock()

		if attempt >= s.Retries || !p.sleep(backoffBound(s, attempt)) {
			j.fail(retry, errs)
			return
		}

		j.retries++
		pending = retry
	}
}

func (p *Pool[T]) attempt(j *job[T], batch []T) (err error) {
	ctx := p.ctx

	if j.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(p.ctx, j.timeout)
		defer cancel()

		w := &overrun{}
		stop := context.AfterFunc(ctx, func() { p.overran(ctx, w) })
		defer func() {
			if ctx.Err() == context.DeadlineExceeded {
				j.timeouts++
			}
			if !stop() {
				p.returned(w)
			}
		}()
	}

	defer func() {
		if r := recover(); r != nil {
			j.panics++
			err = &PanicError{Value: r, Stack: debug.Stack()}
		}
	}()

	return j.worker(ctx, batch)
}

type overrun struct {
	returned bool
	counted  bool
}

func (p *Pool[T]) overran(ctx context.Context, w *overrun) {
	if ctx.Err() != context.DeadlineExceeded {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if !w.returned {
		p.overdue++
		w.counted = true
	}
}

func (p *Pool[T]) returned(w *overrun) {
	p.mu.Lock()
	defer p.mu.Unlock()

	w.returned = true
	if w.counted {
		p.overdue--
	}
}

func (j *job[T]) settle(pending []T, err error) ([]T, []error) {
	if err == nil {
		j.succeed(pending)
		return nil, nil
	}

	taskErrs, ok := err.(TaskErrors)
	if !ok {
		if errors.Is(err, ErrPermanent) {
			j.fail(pending, []error{err})
			return nil, nil
		}
		return pending, []error{err}
	}

	if len(taskErrs) == 0 {
		j.succeed(pending)
		return nil, nil
	}
	if err := taskErrs.check(len(pending)); err != nil {
		j.fail(pending, []error{err})
		return nil, nil
	}

	var done, retry, lost []T
	var retryErrs, lostErrs []error

	for i, task := range pending {
		taskErr, failed := taskErrs[i]

		switch {
		case !failed:
			done = append(done, task)
		case errors.Is(taskErr, ErrPermanent):
			lost = append(lost, task)
			lostErrs = append(lostErrs, taskErr)
		default:
			retry = append(retry, task)
			retryErrs = append(retryErrs, taskErr)
		}
	}

	if len(done) > 0 {
		j.succeed(done)
	}
	if len(lost) > 0 {
		j.fail(lost, lostErrs)
	}

	return retry, retryErrs
}

func (j *job[T]) succeed(tasks []T) {
	j.succeeded += len(tasks)

	for _, f := range j.onSuccess {
		f(tasks)
	}
}

func (j *job[T]) fail(tasks []T, errs []error) {
	j.failed += len(tasks)

	if len(errs) == 1 {
		for _, f := range j.onFailure {
			f(tasks, errs[0])
		}
		return
	}

	for i := range tasks {
		for _, f := range j.onFailure {
			f(tasks[i:i+1:i+1], errs[i])
		}
	}
}

func backoffBound(s Settings, attempt int) time.Duration {
	bound := s.RetryBackoff

	for range attempt {
		if bound <= 0 || bound > s.RetryBackoffMax/2 {
			break
		}
		bound *= 2
	}

	return bound
}

func (p *Pool[T]) sleep(max time.Duration) bool {
	if p.ctx.Err() != nil {
		return false
	}
	if max <= 0 {
		return true
	}

	timer := time.NewTimer(rand.N(max + 1))
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-p.ctx.Done():
		return false
	}
}
