// Package laborunion provides a worker pool that adapts while it runs: a bounded
// queue, a resizable set of workers, batching, retries, timeouts, and live config.
//
// The same rules hold across the whole package:
//
//   - A new pool runs with DefaultSettings.
//   - An invalid argument is rejected with an error that wraps ErrInvalid. It is never adjusted.
//   - After Shutdown, every call that would change a pool returns ErrClosed.
//   - A hook is a function registered with an On method. A hook is added to the
//     ones already registered, hooks run in registration order, and a hook sees
//     only what happens after it was registered.
package laborunion

import (
	"errors"
	"fmt"
	"time"
)

var (
	// ErrClosed is returned by every call that would change a pool after Shutdown.
	ErrClosed = errors.New("laborunion: pool is closed")

	// ErrFull is returned by TrySubmit when the queue has no room.
	ErrFull = errors.New("laborunion: queue is full")

	// ErrAborted is reported for tasks that were still queued when Shutdown gave up on them.
	ErrAborted = errors.New("laborunion: aborted by shutdown")

	// ErrPermanent marks an error made with Permanent.
	ErrPermanent = errors.New("laborunion: permanent failure")

	// ErrInvalid is wrapped by the error returned for an argument outside its valid range.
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

// Permanent marks an error as not worth retrying. A worker function that
// returns it fails at once, whatever the Retries setting. The returned error
// keeps the message of err and matches both err and ErrPermanent with errors.Is.
// Permanent(nil) is nil.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

type permanentError struct {
	err error
}

func (e *permanentError) Error() string {
	return e.err.Error()
}

func (e *permanentError) Unwrap() error {
	return e.err
}

func (e *permanentError) Is(target error) bool {
	return target == ErrPermanent
}

// TaskErrors is returned by a worker function to report that only some tasks
// of its batch failed. It maps the index of a task, in the batch the worker
// function was called with, to that task's error.
//
// Tasks that are not listed succeeded. Listed tasks are retried as a smaller
// batch, except those whose error was made with Permanent. A listed task
// reaches the failure hooks on its own, with its own error. An empty
// TaskErrors means no task failed.
//
// The pool recognizes TaskErrors only when it is returned as is, not wrapped.
// An index outside the batch or a nil error fails the whole batch with an
// error that wraps ErrInvalid.
type TaskErrors map[int]error

func (e TaskErrors) Error() string {
	return fmt.Sprintf("laborunion: %d tasks failed", len(e))
}

func (e TaskErrors) check(size int) error {
	for i, err := range e {
		if i < 0 || i >= size {
			return fmt.Errorf("%w: task errors name index %d, outside the batch of %d", ErrInvalid, i, size)
		}
		if err == nil {
			return fmt.Errorf("%w: task errors hold a nil error at index %d", ErrInvalid, i)
		}
	}
	return nil
}

// Stats is a snapshot of what a pool has done and is doing.
//
// Once a pool is idle, Submitted equals Succeeded plus Failed. At any moment,
// Submitted equals Succeeded plus Failed plus Queued plus InFlight.
type Stats struct {
	// Submitted is the number of tasks accepted by Submit and TrySubmit.
	Submitted int64

	// Succeeded is the number of tasks reported to the success hooks.
	Succeeded int64

	// Failed is the number of tasks reported to the failure hooks.
	Failed int64

	// Aborted is the part of Failed that Shutdown gave up on while still queued.
	Aborted int64

	// Retries is the number of additional attempts made after a failed one.
	Retries int64

	// Panics is the number of attempts in which the worker function panicked.
	Panics int64

	// Timeouts is the number of finished attempts that ran past BatchTimeout.
	Timeouts int64

	// Queued is the number of tasks waiting in the queue.
	Queued int

	// InFlight is the number of tasks taken from the queue whose batch has not finished.
	InFlight int

	// Workers is the number of workers currently running.
	Workers int

	// Overdue is the number of workers whose worker function is still running
	// after its BatchTimeout passed. A worker function that ignores its context
	// keeps its worker in this state until it returns.
	Overdue int
}

// Settings is the complete set of values that can be changed while a pool is running.
type Settings struct {
	// Workers is the number of workers. Zero pauses the pool.
	Workers int

	// QueueSize is how many tasks can wait in the queue before Submit blocks.
	QueueSize int

	// BatchSize is the maximum number of tasks handed to the worker function at once.
	BatchSize int

	// BatchLinger is how long a worker waits for a batch to fill up before
	// processing a partial one. Zero means partial batches are processed immediately.
	BatchLinger time.Duration

	// BatchTimeout is how long one attempt of a batch may take before the context
	// passed to the worker function is cancelled. Zero means no limit.
	BatchTimeout time.Duration

	// Retries is how many additional attempts a failed batch gets.
	Retries int

	// RetryBackoff is the upper bound of the randomized sleep before the first
	// retry. Zero means no sleep.
	RetryBackoff time.Duration

	// RetryBackoffMax is how far the upper bound may grow: it doubles with every
	// further retry for as long as it stays within RetryBackoffMax.
	// Zero means the bound does not grow.
	RetryBackoffMax time.Duration
}

// DefaultSettings returns the settings a new pool runs with.
func DefaultSettings() Settings {
	return Settings{
		Workers:         1,
		QueueSize:       1,
		BatchSize:       1,
		BatchLinger:     100 * time.Millisecond,
		Retries:         3,
		RetryBackoff:    5 * time.Millisecond,
		RetryBackoffMax: time.Second,
	}
}

// Validate reports the first value that is outside its valid range.
func (s Settings) Validate() error {
	if s.Workers < 0 {
		return fmt.Errorf("%w: workers must not be negative, got %d", ErrInvalid, s.Workers)
	}
	if s.QueueSize < 1 {
		return fmt.Errorf("%w: queue size must be at least 1, got %d", ErrInvalid, s.QueueSize)
	}
	if s.BatchSize < 1 {
		return fmt.Errorf("%w: batch size must be at least 1, got %d", ErrInvalid, s.BatchSize)
	}
	if s.BatchLinger < 0 {
		return fmt.Errorf("%w: batch linger must not be negative, got %v", ErrInvalid, s.BatchLinger)
	}
	if s.BatchTimeout < 0 {
		return fmt.Errorf("%w: batch timeout must not be negative, got %v", ErrInvalid, s.BatchTimeout)
	}
	if s.Retries < 0 {
		return fmt.Errorf("%w: retries must not be negative, got %d", ErrInvalid, s.Retries)
	}
	if s.RetryBackoff < 0 {
		return fmt.Errorf("%w: retry backoff must not be negative, got %v", ErrInvalid, s.RetryBackoff)
	}
	if s.RetryBackoffMax < 0 {
		return fmt.Errorf("%w: retry backoff max must not be negative, got %v", ErrInvalid, s.RetryBackoffMax)
	}
	return nil
}
