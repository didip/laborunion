// Package laborunion provides a dynamically resizable worker pool with batching and retries.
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

const (
	defaultQueueSize    = 1
	defaultBatchSize    = 1
	defaultBatchLinger  = 100 * time.Millisecond
	defaultRetries      = 3
	defaultRetryBackoff = 5 * time.Millisecond
)

var (
	// ErrClosed is returned when the pool no longer accepts tasks or workers.
	ErrClosed = errors.New("laborunion: pool is closed")

	// ErrAborted is reported for tasks that were still queued when shutdown gave up on them.
	ErrAborted = errors.New("laborunion: aborted by shutdown")

	// ErrInvalid is returned when a setting is given a value outside its valid range.
	ErrInvalid = errors.New("laborunion: invalid value")
)

// PanicError is the error reported when the worker function panics.
type PanicError struct {
	Value any
	Stack []byte
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("laborunion: worker panicked: %v", e.Value)
}

// Option configures a Pool at construction time.
type Option[T any] func(*Pool[T])

// WithOnBatch sets a function to be executed right before a batch is handed to the worker function.
func WithOnBatch[T any](f func(batch []T)) Option[T] {
	return func(p *Pool[T]) { p.onBatch = f }
}

// WithOnSuccess sets a function to be executed when a batch finished successfully.
func WithOnSuccess[T any](f func(batch []T)) Option[T] {
	return func(p *Pool[T]) { p.onSuccess = f }
}

// WithOnFailure sets a function to be executed when a batch failed for good.
func WithOnFailure[T any](f func(batch []T, err error)) Option[T] {
	return func(p *Pool[T]) { p.onFailure = f }
}

// WithOnWorkerStart sets a function to be executed when a worker starts.
func WithOnWorkerStart[T any](f func()) Option[T] {
	return func(p *Pool[T]) { p.onWorkerStart = f }
}

// WithOnWorkerStop sets a function to be executed when a worker stops.
func WithOnWorkerStop[T any](f func()) Option[T] {
	return func(p *Pool[T]) { p.onWorkerStop = f }
}

// Pool is a worker pool. Every task accepted by Submit or TrySubmit ends in
// exactly one call of either the success hook or the failure hook.
type Pool[T any] struct {
	worker func(ctx context.Context, batch []T) error

	onBatch       func([]T)
	onSuccess     func([]T)
	onFailure     func([]T, error)
	onWorkerStart func()
	onWorkerStop  func()

	ctx    context.Context
	cancel context.CancelFunc

	mu   sync.Mutex
	cond *sync.Cond

	queue    []T
	inFlight int

	queueSize    int
	batchSize    int
	batchLinger  time.Duration
	retries      int
	retryBackoff time.Duration

	target  int
	running int
	live    int

	closed  bool
	aborted bool
}

// New creates a pool that processes batches of tasks with the worker function.
// The pool starts with zero workers; call SetWorkerCount to start some.
func New[T any](worker func(ctx context.Context, batch []T) error, opts ...Option[T]) (*Pool[T], error) {
	if worker == nil {
		return nil, fmt.Errorf("%w: worker function must not be nil", ErrInvalid)
	}

	ctx, cancel := context.WithCancel(context.Background())

	p := &Pool[T]{
		worker:       worker,
		ctx:          ctx,
		cancel:       cancel,
		queueSize:    defaultQueueSize,
		batchSize:    defaultBatchSize,
		batchLinger:  defaultBatchLinger,
		retries:      defaultRetries,
		retryBackoff: defaultRetryBackoff,
	}
	p.cond = sync.NewCond(&p.mu)

	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}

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
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(p.queue) < p.queueSize {
			p.queue = append(p.queue, task)
			p.cond.Broadcast()
			return nil
		}
		if !watching {
			stop := context.AfterFunc(ctx, p.wake)
			defer stop()
			watching = true
		}
		p.cond.Wait()
	}
}

// TrySubmit queues a task without blocking. It returns false if the queue is full or the pool is closed.
func (p *Pool[T]) TrySubmit(task T) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed || len(p.queue) >= p.queueSize {
		return false
	}

	p.queue = append(p.queue, task)
	p.cond.Broadcast()
	return true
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
			stop := context.AfterFunc(ctx, p.wake)
			defer stop()
			watching = true
		}
		p.cond.Wait()
	}
}

// Shutdown stops accepting tasks, lets the workers drain the queue, and returns nil
// once every worker has exited.
//
// If ctx ends first, the context passed to the worker function is cancelled, tasks
// still queued are reported to the failure hook with ErrAborted, and the context's
// error is returned. If no worker is left to drain the queue, the queued tasks are
// reported the same way and ErrAborted is returned.
func (p *Pool[T]) Shutdown(ctx context.Context) error {
	p.mu.Lock()

	p.closed = true
	p.cond.Broadcast()

	stop := context.AfterFunc(ctx, p.wake)
	defer stop()

	for p.live > 0 && ctx.Err() == nil {
		p.cond.Wait()
	}

	drained := p.live == 0
	leftover := p.queue
	p.queue = nil
	p.aborted = true
	p.cancel()
	p.cond.Broadcast()

	p.mu.Unlock()

	if len(leftover) > 0 && p.onFailure != nil {
		p.onFailure(leftover, ErrAborted)
	}

	if !drained {
		return ctx.Err()
	}
	if len(leftover) > 0 {
		return ErrAborted
	}
	return nil
}

// SetWorkerCount sets the number of workers. Extra workers start immediately;
// surplus workers stop after finishing the batch they are working on.
func (p *Pool[T]) SetWorkerCount(n int) error {
	if n < 0 {
		return fmt.Errorf("%w: worker count must not be negative, got %d", ErrInvalid, n)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return ErrClosed
	}

	p.target = n
	for p.running < p.target {
		p.running++
		p.live++
		go p.run()
	}
	p.cond.Broadcast()

	return nil
}

// SetBatchSize sets the maximum number of tasks handed to the worker function at once.
func (p *Pool[T]) SetBatchSize(n int) error {
	if n < 1 {
		return fmt.Errorf("%w: batch size must be at least 1, got %d", ErrInvalid, n)
	}

	p.mu.Lock()
	p.batchSize = n
	p.cond.Broadcast()
	p.mu.Unlock()

	return nil
}

// SetBatchLinger sets how long a worker waits for a batch to fill up before
// processing a partial one. Zero means partial batches are processed immediately.
func (p *Pool[T]) SetBatchLinger(d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("%w: batch linger must not be negative, got %v", ErrInvalid, d)
	}

	p.mu.Lock()
	p.batchLinger = d
	p.cond.Broadcast()
	p.mu.Unlock()

	return nil
}

// SetQueueSize sets how many tasks can wait in the queue before Submit blocks.
// Shrinking below the current backlog does not drop tasks.
func (p *Pool[T]) SetQueueSize(n int) error {
	if n < 1 {
		return fmt.Errorf("%w: queue size must be at least 1, got %d", ErrInvalid, n)
	}

	p.mu.Lock()
	p.queueSize = n
	p.cond.Broadcast()
	p.mu.Unlock()

	return nil
}

// SetRetries sets how many additional attempts a failed batch gets.
func (p *Pool[T]) SetRetries(n int) error {
	if n < 0 {
		return fmt.Errorf("%w: retries must not be negative, got %d", ErrInvalid, n)
	}

	p.mu.Lock()
	p.retries = n
	p.mu.Unlock()

	return nil
}

// SetRetryBackoff sets the upper bound of the randomized sleep between attempts.
// Zero means no sleep.
func (p *Pool[T]) SetRetryBackoff(max time.Duration) error {
	if max < 0 {
		return fmt.Errorf("%w: retry backoff must not be negative, got %v", ErrInvalid, max)
	}

	p.mu.Lock()
	p.retryBackoff = max
	p.mu.Unlock()

	return nil
}

// WorkerCount returns the number of workers the pool is set to run.
func (p *Pool[T]) WorkerCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.target
}

// Queued returns the number of tasks waiting in the queue.
func (p *Pool[T]) Queued() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.queue)
}

// InFlight returns the number of tasks currently being processed.
func (p *Pool[T]) InFlight() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inFlight
}

func (p *Pool[T]) wake() {
	p.mu.Lock()
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *Pool[T]) run() {
	if p.onWorkerStart != nil {
		p.onWorkerStart()
	}

	for {
		batch, ok := p.next()
		if !ok {
			break
		}
		p.process(batch)
	}

	if p.onWorkerStop != nil {
		p.onWorkerStop()
	}

	p.mu.Lock()
	p.live--
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *Pool[T]) next() ([]T, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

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
		if p.aborted || p.running > p.target {
			p.running--
			return nil, false
		}

		n := len(p.queue)

		if n == 0 {
			if p.closed {
				p.running--
				return nil, false
			}
			stopTimer()
			p.cond.Wait()
			continue
		}

		if n >= p.batchSize || n >= p.queueSize || p.closed || p.batchLinger <= 0 {
			return p.take(), true
		}

		if deadline.IsZero() {
			deadline = time.Now().Add(p.batchLinger)
			timer = time.AfterFunc(p.batchLinger, p.wake)
		} else if !time.Now().Before(deadline) {
			return p.take(), true
		}

		p.cond.Wait()
	}
}

func (p *Pool[T]) take() []T {
	n := min(len(p.queue), p.batchSize)

	batch := make([]T, n)
	copy(batch, p.queue)
	clear(p.queue[:n])
	p.queue = p.queue[n:]

	p.inFlight += n
	p.cond.Broadcast()

	return batch
}

func (p *Pool[T]) process(batch []T) {
	if p.onBatch != nil {
		p.onBatch(batch)
	}

	err := p.attempt(batch)

	for attempt := 0; err != nil; attempt++ {
		p.mu.Lock()
		retries, backoff := p.retries, p.retryBackoff
		p.mu.Unlock()

		if attempt >= retries || !p.sleep(backoff) {
			break
		}

		err = p.attempt(batch)
	}

	if err != nil {
		if p.onFailure != nil {
			p.onFailure(batch, err)
		}
	} else if p.onSuccess != nil {
		p.onSuccess(batch)
	}

	p.mu.Lock()
	p.inFlight -= len(batch)
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *Pool[T]) attempt(batch []T) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &PanicError{Value: r, Stack: debug.Stack()}
		}
	}()

	return p.worker(p.ctx, batch)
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
