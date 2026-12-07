package laborunion

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

const fileSettleTime = 50 * time.Millisecond

// Source produces configs for Live.Watch. Next blocks until a new config is
// available, a read or decode attempt failed, or ctx ends.
type Source[C any] interface {
	Next(ctx context.Context) (C, error)
}

// NewPollSource creates a source that fetches raw bytes on an interval and
// decodes them whenever they differ from the previous fetch.
// The source must be used by a single Watch.
func NewPollSource[C any](fetch func(ctx context.Context) ([]byte, error), decode func(raw []byte) (C, error), interval time.Duration) (Source[C], error) {
	if err := checkSource(fetch == nil, decode == nil); err != nil {
		return nil, err
	}
	if err := checkInterval(interval); err != nil {
		return nil, err
	}

	wait := func(ctx context.Context) error {
		timer := time.NewTimer(interval)
		defer timer.Stop()

		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return &source[C]{fetch: fetch, decode: decode, wait: wait}, nil
}

// NewChannelSource creates a source that fetches raw bytes once at the start
// and again every time the trigger channel delivers a value, and decodes them
// whenever they differ from the previous fetch. The channel can carry anything:
// operating system signals, ticks, or events of your own. Once the channel is
// closed the source produces nothing more.
// The source must be used by a single Watch.
func NewChannelSource[C, E any](fetch func(ctx context.Context) ([]byte, error), decode func(raw []byte) (C, error), trigger <-chan E) (Source[C], error) {
	if err := checkSource(fetch == nil, decode == nil); err != nil {
		return nil, err
	}
	if trigger == nil {
		return nil, fmt.Errorf("%w: trigger channel must not be nil", ErrInvalid)
	}

	wait := func(ctx context.Context) error {
		select {
		case _, open := <-trigger:
			if open {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return &source[C]{fetch: fetch, decode: decode, wait: wait}, nil
}

// NewFileSource creates a source that reads a file and decodes it whenever its
// content changed. The file is read again as soon as the operating system
// reports a change in its directory, and at least once per interval, which
// covers filesystems that report no changes. A file replaced by renaming
// another one over it, or through a symbolic link, is picked up as well.
//
// The source stops watching the directory when the context passed to Next ends.
// The source must be used by a single Watch.
func NewFileSource[C any](path string, decode func(raw []byte) (C, error), interval time.Duration) (Source[C], error) {
	if path == "" {
		return nil, fmt.Errorf("%w: path must not be empty", ErrInvalid)
	}
	if err := checkSource(false, decode == nil); err != nil {
		return nil, err
	}
	if err := checkInterval(interval); err != nil {
		return nil, err
	}

	fetch := func(context.Context) ([]byte, error) {
		return os.ReadFile(path)
	}
	watch := &fileWatch{dir: filepath.Dir(path), interval: interval}

	return &source[C]{fetch: fetch, decode: decode, wait: watch.wait}, nil
}

func checkSource(nilFetch, nilDecode bool) error {
	if nilFetch {
		return fmt.Errorf("%w: fetch function must not be nil", ErrInvalid)
	}
	if nilDecode {
		return fmt.Errorf("%w: decode function must not be nil", ErrInvalid)
	}
	return nil
}

func checkInterval(interval time.Duration) error {
	if interval <= 0 {
		return fmt.Errorf("%w: interval must be positive, got %v", ErrInvalid, interval)
	}
	return nil
}

type source[C any] struct {
	fetch  func(ctx context.Context) ([]byte, error)
	decode func(raw []byte) (C, error)
	wait   func(ctx context.Context) error

	started bool
	seen    bool
	last    []byte
}

func (s *source[C]) Next(ctx context.Context) (C, error) {
	var zero C

	for {
		if s.started {
			if err := s.wait(ctx); err != nil {
				return zero, err
			}
		}
		s.started = true

		raw, err := s.fetch(ctx)
		if err != nil {
			return zero, err
		}
		if s.seen && bytes.Equal(raw, s.last) {
			continue
		}
		s.seen = true
		s.last = raw

		return s.decode(raw)
	}
}

type fileWatch struct {
	dir      string
	interval time.Duration

	watcher *fsnotify.Watcher
	failed  bool
}

func (w *fileWatch) wait(ctx context.Context) error {
	if w.watcher == nil && !w.failed {
		if err := w.open(ctx); err != nil {
			w.failed = true
			return fmt.Errorf("laborunion: cannot watch %v, reading the file every %v instead: %w", w.dir, w.interval, err)
		}
	}

	var events <-chan fsnotify.Event
	var errs <-chan error

	if w.watcher != nil {
		events, errs = w.watcher.Events, w.watcher.Errors
	}

	timer := time.NewTimer(w.interval)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-timer.C:
		return nil

	case _, open := <-events:
		if !open {
			w.watcher = nil
			return ctx.Err()
		}
		return w.settle(ctx, events)

	case err, open := <-errs:
		if !open {
			w.watcher = nil
			return ctx.Err()
		}
		return fmt.Errorf("laborunion: watching %v: %w", w.dir, err)
	}
}

func (w *fileWatch) open(ctx context.Context) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	if err := watcher.Add(w.dir); err != nil {
		watcher.Close()
		return err
	}

	context.AfterFunc(ctx, func() { watcher.Close() })
	w.watcher = watcher

	return nil
}

func (w *fileWatch) settle(ctx context.Context, events <-chan fsnotify.Event) error {
	timer := time.NewTimer(fileSettleTime)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		case _, open := <-events:
			if !open {
				w.watcher = nil
				return ctx.Err()
			}
		}
	}
}
