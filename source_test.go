package laborunion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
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

func Test_PollSourceSkipsUnchangedBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fetches, decodes atomic.Int64

		src, err := NewPollSource(
			func(ctx context.Context) ([]byte, error) { fetches.Add(1); return []byte("1"), nil },
			func(raw []byte) (int, error) { decodes.Add(1); return decodeInt(raw) },
			time.Second,
		)
		if err != nil {
			t.Fatalf("Failed to create poll source: %v", err)
		}

		if config, err := src.Next(t.Context()); config != 1 || err != nil {
			t.Fatalf("Expected 1 from the first fetch. Got: %v, %v", config, err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := src.Next(ctx)
			result <- err
		}()

		time.Sleep(10 * time.Second)
		synctest.Wait()

		if fetches.Load() != 11 || decodes.Load() != 1 {
			t.Fatalf("Expected 11 fetches and 1 decode. Got: %v and %v", fetches.Load(), decodes.Load())
		}

		cancel()

		if err := <-result; err != context.Canceled {
			t.Fatalf("Expected context.Canceled. Got: %v", err)
		}
	})
}

func Test_PollSourceRecoversAfterError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fetches atomic.Int64

		src, err := NewPollSource(
			func(ctx context.Context) ([]byte, error) {
				if fetches.Add(1) == 1 {
					return nil, fmt.Errorf("config store is down")
				}
				return []byte("3"), nil
			},
			decodeInt,
			time.Second,
		)
		if err != nil {
			t.Fatalf("Failed to create poll source: %v", err)
		}

		if _, err := src.Next(t.Context()); err == nil {
			t.Fatalf("Expected the fetch error")
		}
		if config, err := src.Next(t.Context()); config != 3 || err != nil {
			t.Fatalf("Expected 3 once the source recovered. Got: %v, %v", config, err)
		}
	})
}

func Test_ChannelSourceHonorsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, err := NewChannelSource(
			func(ctx context.Context) ([]byte, error) { return []byte("1"), nil },
			decodeInt,
			make(chan struct{}),
		)
		if err != nil {
			t.Fatalf("Failed to create channel source: %v", err)
		}

		src.Next(t.Context())

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		if _, err := src.Next(ctx); err != context.DeadlineExceeded {
			t.Fatalf("Expected context.DeadlineExceeded. Got: %v", err)
		}
	})
}

func Test_WatchFileCreatedLater(t *testing.T) {
	var reported atomic.Int64

	path := filepath.Join(t.TempDir(), "workers")

	l := NewLive(1)
	l.OnError(func(err error) { reported.Add(1) })

	src, err := NewFileSource(path, decodeInt, time.Hour)
	if err != nil {
		t.Fatalf("Failed to create file source: %v", err)
	}

	go l.Watch(t.Context(), src)

	if !eventually(func() bool { return reported.Load() == 1 }) {
		t.Fatalf("Expected the missing file to be reported. Got: %v reports", reported.Load())
	}

	os.WriteFile(path, []byte("5"), 0o644)

	if !eventually(func() bool { return l.Get() == 5 }) {
		t.Fatalf("Expected 5 once the file was created. Got: %v", l.Get())
	}
	if reported.Load() != 1 {
		t.Fatalf("Expected the missing file to be reported once. Got: %v", reported.Load())
	}
}

func Test_WatchFileBehindSymbolicLinks(t *testing.T) {
	dir := t.TempDir()

	os.Mkdir(filepath.Join(dir, "v1"), 0o755)
	os.WriteFile(filepath.Join(dir, "v1", "workers"), []byte("2"), 0o644)
	os.Symlink("v1", filepath.Join(dir, "..data"))
	os.Symlink(filepath.Join("..data", "workers"), filepath.Join(dir, "workers"))

	l := NewLive(1)

	src, err := NewFileSource(filepath.Join(dir, "workers"), decodeInt, time.Hour)
	if err != nil {
		t.Fatalf("Failed to create file source: %v", err)
	}

	go l.Watch(t.Context(), src)

	if !eventually(func() bool { return l.Get() == 2 }) {
		t.Fatalf("Expected 2 from the initial file. Got: %v", l.Get())
	}

	os.Mkdir(filepath.Join(dir, "v2"), 0o755)
	os.WriteFile(filepath.Join(dir, "v2", "workers"), []byte("6"), 0o644)
	os.Symlink("v2", filepath.Join(dir, "..data.new"))
	os.Rename(filepath.Join(dir, "..data.new"), filepath.Join(dir, "..data"))

	if !eventually(func() bool { return l.Get() == 6 }) {
		t.Fatalf("Expected 6 after the link was switched. Got: %v", l.Get())
	}
}

func Test_UnwatchableDirectoryFallsBackToInterval(t *testing.T) {
	var mu sync.Mutex
	var messages []string

	dir := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(dir, "workers")

	l := NewLive(1)
	l.OnError(func(err error) {
		mu.Lock()
		messages = append(messages, err.Error())
		mu.Unlock()
	})

	src, err := NewFileSource(path, decodeInt, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("Failed to create file source: %v", err)
	}

	go l.Watch(t.Context(), src)

	warned := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(strings.Join(messages, "\n"), "cannot watch")
	}
	if !eventually(warned) {
		t.Fatalf("Expected a report that the directory cannot be watched")
	}

	os.Mkdir(dir, 0o755)
	os.WriteFile(path, []byte("4"), 0o644)

	if !eventually(func() bool { return l.Get() == 4 }) {
		t.Fatalf("Expected 4 from reading the file on the interval. Got: %v", l.Get())
	}
}

func Test_FileWatcherIsReleasedWhenContextEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workers")
	os.WriteFile(path, []byte("2"), 0o644)

	baseline := runtime.NumGoroutine()

	l := NewLive(1)

	src, err := NewFileSource(path, decodeInt, time.Hour)
	if err != nil {
		t.Fatalf("Failed to create file source: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- l.Watch(ctx, src)
	}()

	if !eventually(func() bool { return l.Get() == 2 }) {
		t.Fatalf("Expected 2 from the initial file. Got: %v", l.Get())
	}
	if !eventually(func() bool { return runtime.NumGoroutine() > baseline+1 }) {
		t.Fatalf("Expected the watcher to be running")
	}

	cancel()
	<-done

	if !eventually(func() bool { return runtime.NumGoroutine() <= baseline }) {
		t.Fatalf("Expected at most %v goroutines after the context ended. Got: %v", baseline, runtime.NumGoroutine())
	}
}
