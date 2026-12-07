package laborunion

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
)

// Live holds a config of any type that can be replaced while the program is
// running. A replacement is applied everywhere or nowhere: every validate
// hook sees it first, and only if all of them accept it is it stored and
// announced to the change hooks.
//
// The config is shared between all readers, so maps and slices inside it must
// be treated as read-only.
type Live[C any] struct {
	current atomic.Pointer[C]

	mu         sync.Mutex
	onValidate []func(next C) error
	onChange   []func(old, next C)

	errorMu sync.Mutex
	onError []func(err error)
}

// NewLive creates a Live holding the initial config.
func NewLive[C any](initial C) *Live[C] {
	l := &Live[C]{}
	l.current.Store(&initial)
	return l
}

// Get returns the current config. It never blocks.
func (l *Live[C]) Get() C {
	return *l.current.Load()
}

// Set replaces the config. If any validate hook rejects it, the error is
// returned and nothing changes. Change hooks must not call Set, OnValidate,
// OnChange or Bind.
func (l *Live[C]) Set(next C) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, f := range l.onValidate {
		if err := f(next); err != nil {
			return err
		}
	}

	old := *l.current.Load()
	l.current.Store(&next)

	for _, f := range l.onChange {
		f(old, next)
	}

	return nil
}

// OnValidate registers a hook that can reject a config before it is applied.
func (l *Live[C]) OnValidate(f func(next C) error) error {
	if f == nil {
		return errNilHook()
	}

	l.mu.Lock()
	l.onValidate = append(l.onValidate, f)
	l.mu.Unlock()

	return nil
}

// OnChange registers a hook to be executed after the config was replaced.
func (l *Live[C]) OnChange(f func(old, next C)) error {
	if f == nil {
		return errNilHook()
	}

	l.mu.Lock()
	l.onChange = append(l.onChange, f)
	l.mu.Unlock()

	return nil
}

// OnError registers a hook that receives errors from Watch and from bound pools.
func (l *Live[C]) OnError(f func(err error)) error {
	if f == nil {
		return errNilHook()
	}

	l.errorMu.Lock()
	l.onError = append(l.onError, f)
	l.errorMu.Unlock()

	return nil
}

// Watch applies every config the source produces until ctx ends, then returns
// the context's error. A config that cannot be read, decoded or validated is
// reported to the error hooks and the current one stays in place.
//
// An error identical to the previous one is not reported again until a config
// was applied in between.
func (l *Live[C]) Watch(ctx context.Context, src Source[C]) error {
	if src == nil {
		return fmt.Errorf("%w: source must not be nil", ErrInvalid)
	}

	reported := ""
	report := func(err error) {
		if message := err.Error(); message != reported {
			reported = message
			l.report(err)
		}
	}

	for {
		next, err := src.Next(ctx)

		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			report(err)
			continue
		}
		if err := l.Set(next); err != nil {
			report(err)
			continue
		}

		reported = ""
	}
}

func (l *Live[C]) report(err error) {
	l.errorMu.Lock()
	onError := l.onError
	l.errorMu.Unlock()

	for _, f := range onError {
		f(err)
	}
}

// Bind keeps a pool's settings in step with a Live config. The settings
// function maps the config to the pool's settings; it should start from
// DefaultSettings and override what the config controls.
//
// The current config is applied immediately. Afterwards, a config that maps to
// invalid settings is rejected before anything changes.
func Bind[T, C any](l *Live[C], p *Pool[T], settings func(C) Settings) error {
	if l == nil || p == nil || settings == nil {
		return fmt.Errorf("%w: live, pool and settings function must not be nil", ErrInvalid)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if err := p.Apply(settings(*l.current.Load())); err != nil {
		return err
	}

	l.onValidate = append(l.onValidate, func(next C) error {
		return settings(next).Validate()
	})
	l.onChange = append(l.onChange, func(old, next C) {
		if err := p.Apply(settings(next)); err != nil {
			l.report(err)
		}
	})

	return nil
}
