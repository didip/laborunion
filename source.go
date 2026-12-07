package laborunion

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"time"
)

// Source produces configs for Live.Watch. Next blocks until a new config is
// available, a read or decode attempt failed, or ctx ends.
type Source[C any] interface {
	Next(ctx context.Context) (C, error)
}

// NewPollSource creates a source that fetches raw bytes on an interval and
// decodes them whenever they differ from the previous fetch.
// The source must be used by a single Watch.
func NewPollSource[C any](fetch func(ctx context.Context) ([]byte, error), decode func(raw []byte) (C, error), interval time.Duration) (Source[C], error) {
	if fetch == nil {
		return nil, fmt.Errorf("%w: fetch function must not be nil", ErrInvalid)
	}
	if decode == nil {
		return nil, fmt.Errorf("%w: decode function must not be nil", ErrInvalid)
	}
	if interval <= 0 {
		return nil, fmt.Errorf("%w: interval must be positive, got %v", ErrInvalid, interval)
	}

	return &pollSource[C]{fetch: fetch, decode: decode, interval: interval}, nil
}

// NewFileSource creates a source that reads a file on an interval and decodes
// it whenever its content changed. The source must be used by a single Watch.
func NewFileSource[C any](path string, decode func(raw []byte) (C, error), interval time.Duration) (Source[C], error) {
	if path == "" {
		return nil, fmt.Errorf("%w: path must not be empty", ErrInvalid)
	}

	return NewPollSource(func(context.Context) ([]byte, error) {
		return os.ReadFile(path)
	}, decode, interval)
}

type pollSource[C any] struct {
	fetch    func(ctx context.Context) ([]byte, error)
	decode   func(raw []byte) (C, error)
	interval time.Duration

	polled bool
	seen   bool
	last   []byte
}

func (s *pollSource[C]) Next(ctx context.Context) (C, error) {
	var zero C

	for {
		if s.polled {
			timer := time.NewTimer(s.interval)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return zero, ctx.Err()
			}
		}
		s.polled = true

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
