package laborunion

import (
	"context"
	"crypto/sha256"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const benchQueueSize = 1024

var benchPayload = make([]byte, 1024)

func benchNoop(int) {}

func benchHash(int) {
	sum := sha256.Sum256(benchPayload)
	runtime.KeepAlive(sum)
}

func benchPool(b *testing.B, workers, batchSize int, work func(int)) {
	p, err := New(func(ctx context.Context, batch []int) error {
		for _, task := range batch {
			work(task)
		}
		return nil
	})
	if err != nil {
		b.Fatalf("Failed to create pool: %v", err)
	}

	err = p.Apply(Settings{
		Workers:      workers,
		QueueSize:    benchQueueSize,
		BatchSize:    batchSize,
		BatchLinger:  time.Millisecond,
		Retries:      0,
		RetryBackoff: 0,
	})
	if err != nil {
		b.Fatalf("Failed to apply settings: %v", err)
	}

	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			p.Submit(ctx, 1)
		}
	})
	p.Wait(ctx)

	b.StopTimer()
	p.Shutdown(ctx)
}

func benchChannel(b *testing.B, workers int, work func(int)) {
	tasks := make(chan int, benchQueueSize)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for task := range tasks {
				work(task)
			}
		})
	}

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			tasks <- 1
		}
	})
	close(tasks)
	wg.Wait()
}

func benchWorkerCounts() []int {
	counts := []int{1, 4}
	if n := runtime.GOMAXPROCS(0); n > 4 {
		counts = append(counts, n)
	}
	return counts
}

func BenchmarkPool(b *testing.B) {
	for _, workers := range benchWorkerCounts() {
		for _, batchSize := range []int{1, 16, 128} {
			b.Run(fmt.Sprintf("workers=%d/batch=%d", workers, batchSize), func(b *testing.B) {
				benchPool(b, workers, batchSize, benchNoop)
			})
		}
	}
}

func BenchmarkChannel(b *testing.B) {
	for _, workers := range benchWorkerCounts() {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			benchChannel(b, workers, benchNoop)
		})
	}
}

func BenchmarkPoolHash(b *testing.B) {
	for _, batchSize := range []int{1, 16} {
		b.Run(fmt.Sprintf("batch=%d", batchSize), func(b *testing.B) {
			benchPool(b, runtime.GOMAXPROCS(0), batchSize, benchHash)
		})
	}
}

func BenchmarkChannelHash(b *testing.B) {
	benchChannel(b, runtime.GOMAXPROCS(0), benchHash)
}

func BenchmarkTrySubmit(b *testing.B) {
	p, err := New(func(ctx context.Context, batch []int) error { return nil })
	if err != nil {
		b.Fatalf("Failed to create pool: %v", err)
	}

	err = p.Apply(Settings{
		Workers:     1,
		QueueSize:   1 << 16,
		BatchSize:   1024,
		BatchLinger: time.Millisecond,
	})
	if err != nil {
		b.Fatalf("Failed to apply settings: %v", err)
	}

	b.ReportAllocs()

	for b.Loop() {
		for p.TrySubmit(1) != nil {
			runtime.Gosched()
		}
	}

	b.StopTimer()
	p.Shutdown(context.Background())
}

func BenchmarkLiveGet(b *testing.B) {
	l := NewLive(testConfig{Workers: 4, BatchSize: 16})
	var sink atomic.Int64

	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		total := 0
		for pb.Next() {
			total += l.Get().Workers
		}
		sink.Add(int64(total))
	})
}

func BenchmarkApply(b *testing.B) {
	p, err := New(func(ctx context.Context, batch []int) error { return nil })
	if err != nil {
		b.Fatalf("Failed to create pool: %v", err)
	}

	settings := DefaultSettings()
	settings.Workers = 4

	b.ReportAllocs()

	for b.Loop() {
		settings.BatchSize = 1 + settings.BatchSize%64
		p.Apply(settings)
	}

	b.StopTimer()
	p.Shutdown(context.Background())
}
