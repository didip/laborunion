// Package laborunion provides a worker pool that adapts while it runs: a bounded
// queue, a resizable set of workers, batching, retries, and live config.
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

	// Queued is the number of tasks waiting in the queue.
	Queued int

	// InFlight is the number of tasks taken from the queue whose batch has not finished.
	InFlight int

	// Workers is the number of workers currently running.
	Workers int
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

	// Retries is how many additional attempts a failed batch gets.
	Retries int

	// RetryBackoff is the upper bound of the randomized sleep between attempts.
	// Zero means no sleep.
	RetryBackoff time.Duration
}

// DefaultSettings returns the settings a new pool runs with.
func DefaultSettings() Settings {
	return Settings{
		Workers:      1,
		QueueSize:    1,
		BatchSize:    1,
		BatchLinger:  100 * time.Millisecond,
		Retries:      3,
		RetryBackoff: 5 * time.Millisecond,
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
	if s.Retries < 0 {
		return fmt.Errorf("%w: retries must not be negative, got %d", ErrInvalid, s.Retries)
	}
	if s.RetryBackoff < 0 {
		return fmt.Errorf("%w: retry backoff must not be negative, got %v", ErrInvalid, s.RetryBackoff)
	}
	return nil
}
