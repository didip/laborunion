package laborunion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func decodeInt(raw []byte) (int, error) {
	return strconv.Atoi(strings.TrimSpace(string(raw)))
}

func workersSettings(workers int) Settings {
	s := DefaultSettings()
	s.Workers = workers
	return s
}

func Test_SourceInvalidArgumentsAreRejected(t *testing.T) {
	fetch := func(ctx context.Context) ([]byte, error) { return nil, nil }
	trigger := make(chan struct{})
	var nilTrigger chan struct{}

	_, nilFetch := NewPollSource(nil, decodeInt, time.Second)
	_, nilDecode := NewPollSource[int](fetch, nil, time.Second)
	_, zeroInterval := NewPollSource(fetch, decodeInt, 0)
	_, channelNilFetch := NewChannelSource(nil, decodeInt, trigger)
	_, channelNilDecode := NewChannelSource[int](fetch, nil, trigger)
	_, channelNilTrigger := NewChannelSource(fetch, decodeInt, nilTrigger)
	_, emptyPath := NewFileSource("", decodeInt, time.Second)
	_, fileNilDecode := NewFileSource[int]("config", nil, time.Second)
	_, fileZeroInterval := NewFileSource("config", decodeInt, 0)

	results := map[string]error{
		"NewPollSource(nil fetch)":      nilFetch,
		"NewPollSource(nil decode)":     nilDecode,
		"NewPollSource(zero interval)":  zeroInterval,
		"NewChannelSource(nil fetch)":   channelNilFetch,
		"NewChannelSource(nil decode)":  channelNilDecode,
		"NewChannelSource(nil trigger)": channelNilTrigger,
		"NewFileSource(empty path)":     emptyPath,
		"NewFileSource(nil decode)":     fileNilDecode,
		"NewFileSource(zero interval)":  fileZeroInterval,
	}

	for call, err := range results {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("Expected ErrInvalid from %v. Got: %v", call, err)
		}
	}
}

func Test_WatchFileSource(t *testing.T) {
	var reported atomic.Int64

	path := filepath.Join(t.TempDir(), "workers")
	os.WriteFile(path, []byte("2"), 0o644)

	p := newPool(t, noopWorker)

	l := NewLive(1)
	l.OnError(func(err error) { reported.Add(1) })

	if err := Bind(l, p, workersSettings); err != nil {
		t.Fatalf("Failed to bind: %v", err)
	}

	src, err := NewFileSource(path, decodeInt, time.Hour)
	if err != nil {
		t.Fatalf("Failed to create file source: %v", err)
	}

	go l.Watch(t.Context(), src)

	if !eventually(func() bool { return p.Settings().Workers == 2 }) {
		t.Fatalf("Expected 2 workers from the initial file. Got: %v", p.Settings().Workers)
	}

	os.WriteFile(path, []byte("4"), 0o644)
	if !eventually(func() bool { return p.Settings().Workers == 4 }) {
		t.Fatalf("Expected 4 workers after the file changed. Got: %v", p.Settings().Workers)
	}

	before := reported.Load()
	os.WriteFile(path, []byte("not a number"), 0o644)
	if !eventually(func() bool { return reported.Load() > before }) {
		t.Fatalf("Expected a decode error to be reported")
	}
	if l.Get() != 4 || p.Settings().Workers != 4 {
		t.Fatalf("Expected config and pool to stay at 4. Got: %v and %v", l.Get(), p.Settings().Workers)
	}

	before = reported.Load()
	os.WriteFile(path, []byte("-1"), 0o644)
	if !eventually(func() bool { return reported.Load() > before }) {
		t.Fatalf("Expected a rejected config to be reported")
	}
	if l.Get() != 4 || p.Settings().Workers != 4 {
		t.Fatalf("Expected config and pool to stay at 4. Got: %v and %v", l.Get(), p.Settings().Workers)
	}

	replacement := path + ".new"
	os.WriteFile(replacement, []byte("3"), 0o644)
	os.Rename(replacement, path)
	if !eventually(func() bool { return p.Settings().Workers == 3 }) {
		t.Fatalf("Expected 3 workers after the file was replaced. Got: %v", p.Settings().Workers)
	}
}

func Test_WatchChannelSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var content atomic.Int64
		content.Store(1)

		fetch := func(ctx context.Context) ([]byte, error) {
			return []byte(strconv.FormatInt(content.Load(), 10)), nil
		}
		trigger := make(chan struct{})

		src, err := NewChannelSource(fetch, decodeInt, trigger)
		if err != nil {
			t.Fatalf("Failed to create channel source: %v", err)
		}

		l := NewLive(0)

		go l.Watch(t.Context(), src)
		synctest.Wait()

		if l.Get() != 1 {
			t.Fatalf("Expected the config to be fetched at the start. Got: %v", l.Get())
		}

		content.Store(2)
		time.Sleep(time.Hour)
		synctest.Wait()

		if l.Get() != 1 {
			t.Fatalf("Expected no fetch without a trigger. Got: %v", l.Get())
		}

		trigger <- struct{}{}
		synctest.Wait()

		if l.Get() != 2 {
			t.Fatalf("Expected the config to be fetched after a trigger. Got: %v", l.Get())
		}

		content.Store(3)
		close(trigger)
		synctest.Wait()

		if l.Get() != 2 {
			t.Fatalf("Expected a closed trigger to fetch nothing. Got: %v", l.Get())
		}
	})
}

func Test_WatchReportsRepeatedErrorOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reported, polls atomic.Int64
		var failing atomic.Bool
		failing.Store(true)

		fetch := func(ctx context.Context) ([]byte, error) {
			n := polls.Add(1)
			if failing.Load() {
				return nil, fmt.Errorf("config store is down")
			}
			return []byte(strconv.FormatInt(n, 10)), nil
		}

		src, err := NewPollSource(fetch, decodeInt, time.Second)
		if err != nil {
			t.Fatalf("Failed to create poll source: %v", err)
		}

		l := NewLive(0)
		l.OnError(func(err error) { reported.Add(1) })

		go l.Watch(t.Context(), src)

		time.Sleep(10 * time.Second)
		synctest.Wait()

		if polls.Load() != 11 {
			t.Fatalf("Expected 11 polls in 10 seconds. Got: %v", polls.Load())
		}
		if reported.Load() != 1 {
			t.Fatalf("Expected the repeated error to be reported once. Got: %v", reported.Load())
		}

		failing.Store(false)
		time.Sleep(time.Second)
		synctest.Wait()

		if l.Get() == 0 {
			t.Fatalf("Expected a config to be applied once the source recovered")
		}

		failing.Store(true)
		time.Sleep(time.Second)
		synctest.Wait()

		if reported.Load() != 2 {
			t.Fatalf("Expected the error to be reported again after a config was applied. Got: %v", reported.Load())
		}
	})
}

func Test_WatchReturnsWhenContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewLive(1)

		src, err := NewPollSource(
			func(ctx context.Context) ([]byte, error) { return []byte("1"), nil },
			decodeInt,
			time.Second,
		)
		if err != nil {
			t.Fatalf("Failed to create poll source: %v", err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			result <- l.Watch(ctx, src)
		}()
		synctest.Wait()

		cancel()

		if err := <-result; err != context.Canceled {
			t.Fatalf("Expected context.Canceled from Watch. Got: %v", err)
		}
	})
}
