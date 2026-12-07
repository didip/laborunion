package laborunion_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/didip/laborunion"
)

type AppConfig struct {
	Greeting    string `json:"greeting"`
	Concurrency int    `json:"concurrency"`
	ChunkSize   int    `json:"chunk_size"`
}

func decodeAppConfig(raw []byte) (AppConfig, error) {
	var c AppConfig
	err := json.Unmarshal(raw, &c)
	return c, err
}

func appSettings(c AppConfig) laborunion.Settings {
	s := laborunion.DefaultSettings()
	s.Workers = c.Concurrency
	s.BatchSize = c.ChunkSize
	return s
}

func Example() {
	pool, err := laborunion.New(func(ctx context.Context, tasks []int) error {
		for _, task := range tasks {
			fmt.Printf("Running a task: %v\n", task)
		}
		return nil
	})
	if err != nil {
		panic(err)
	}

	pool.SetWorkers(5)

	for i := range 10 {
		pool.Submit(context.Background(), i)
	}

	pool.Shutdown(context.Background())

	// Unordered output:
	// Running a task: 0
	// Running a task: 1
	// Running a task: 2
	// Running a task: 3
	// Running a task: 4
	// Running a task: 5
	// Running a task: 6
	// Running a task: 7
	// Running a task: 8
	// Running a task: 9
}

func ExampleBind() {
	live := laborunion.NewLive(AppConfig{Greeting: "hello", Concurrency: 2, ChunkSize: 10})

	pool, _ := laborunion.New(func(ctx context.Context, names []string) error {
		config := live.Get()
		for _, name := range names {
			fmt.Println(config.Greeting, name)
		}
		return nil
	})

	err := laborunion.Bind(live, pool, appSettings)
	if err != nil {
		panic(err)
	}
	fmt.Println(pool.Settings().Workers, pool.Settings().BatchSize)

	pool.Submit(context.Background(), "alice")
	pool.Wait(context.Background())

	live.Set(AppConfig{Greeting: "goodbye", Concurrency: 8, ChunkSize: 50})
	fmt.Println(pool.Settings().Workers, pool.Settings().BatchSize)

	pool.Submit(context.Background(), "alice")
	pool.Wait(context.Background())

	fmt.Println(live.Set(AppConfig{Greeting: "oops", Concurrency: -1, ChunkSize: 50}))
	fmt.Println(live.Get().Greeting, pool.Settings().Workers)

	pool.Shutdown(context.Background())

	// Output:
	// 2 10
	// hello alice
	// 8 50
	// goodbye alice
	// laborunion: invalid value: workers must not be negative, got -1
	// goodbye 8
}

func Example_nestedConfig() {
	type poolConfig struct {
		Workers int `json:"workers"`
		Batch   int `json:"batch"`
	}
	type serviceConfig struct {
		Pools map[string]poolConfig `json:"pools"`
	}

	decode := func(raw string) serviceConfig {
		var c serviceConfig
		json.Unmarshal([]byte(raw), &c)
		return c
	}
	settingsOf := func(name string) func(serviceConfig) laborunion.Settings {
		return func(c serviceConfig) laborunion.Settings {
			s := laborunion.DefaultSettings()
			s.Workers = c.Pools[name].Workers
			s.BatchSize = c.Pools[name].Batch
			return s
		}
	}

	live := laborunion.NewLive(decode(`{"pools": {"email": {"workers": 2, "batch": 10}, "sms": {"workers": 4, "batch": 1}}}`))

	email, _ := laborunion.New(func(ctx context.Context, tasks []string) error { return nil })
	sms, _ := laborunion.New(func(ctx context.Context, tasks []string) error { return nil })

	laborunion.Bind(live, email, settingsOf("email"))
	laborunion.Bind(live, sms, settingsOf("sms"))
	fmt.Println(email.Settings().Workers, email.Settings().BatchSize, sms.Settings().Workers, sms.Settings().BatchSize)

	live.Set(decode(`{"pools": {"email": {"workers": 8, "batch": 50}, "sms": {"workers": 4, "batch": 1}}}`))
	fmt.Println(email.Settings().Workers, email.Settings().BatchSize, sms.Settings().Workers, sms.Settings().BatchSize)

	fmt.Println(live.Set(decode(`{"pools": {"email": {"workers": 8, "batch": 50}}}`)))
	fmt.Println(email.Settings().Workers, sms.Settings().Workers)

	email.Shutdown(context.Background())
	sms.Shutdown(context.Background())

	// Output:
	// 2 10 4 1
	// 8 50 4 1
	// laborunion: invalid value: batch size must be at least 1, got 0
	// 8 4
}

func ExampleNewFileSource() {
	live := laborunion.NewLive(AppConfig{Greeting: "hello", Concurrency: 1, ChunkSize: 1})

	live.OnError(func(err error) {
		fmt.Println("config was not applied:", err)
	})
	live.OnChange(func(old, next AppConfig) {
		fmt.Printf("config changed from %+v to %+v\n", old, next)
	})

	pool, _ := laborunion.New(func(ctx context.Context, names []string) error {
		config := live.Get()
		for _, name := range names {
			fmt.Println(config.Greeting, name)
		}
		return nil
	})

	if err := laborunion.Bind(live, pool, appSettings); err != nil {
		panic(err)
	}

	source, err := laborunion.NewFileSource("app.json", decodeAppConfig, time.Second)
	if err != nil {
		panic(err)
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	go live.Watch(ctx, source)
}

func ExampleNewPollSource() {
	fetch := func(ctx context.Context) ([]byte, error) {
		return []byte(`{"greeting": "hi", "concurrency": 3, "chunk_size": 5}`), nil
	}

	source, err := laborunion.NewPollSource(fetch, decodeAppConfig, 5*time.Second)
	if err != nil {
		panic(err)
	}

	config, err := source.Next(context.Background())
	fmt.Printf("%+v %v\n", config, err)

	// Output:
	// {Greeting:hi Concurrency:3 ChunkSize:5} <nil>
}

func ExampleNewChannelSource() {
	content := `{"greeting": "hello", "concurrency": 1, "chunk_size": 1}`

	fetch := func(ctx context.Context) ([]byte, error) {
		return []byte(content), nil
	}

	hangup := make(chan os.Signal, 1)
	signal.Notify(hangup, syscall.SIGHUP)

	source, err := laborunion.NewChannelSource(fetch, decodeAppConfig, hangup)
	if err != nil {
		panic(err)
	}

	config, _ := source.Next(context.Background())
	fmt.Println(config.Greeting)

	content = `{"greeting": "goodbye", "concurrency": 1, "chunk_size": 1}`
	hangup <- syscall.SIGHUP

	config, _ = source.Next(context.Background())
	fmt.Println(config.Greeting)

	// Output:
	// hello
	// goodbye
}

func ExampleLive_OnValidate() {
	live := laborunion.NewLive(AppConfig{Greeting: "hello", Concurrency: 1, ChunkSize: 1})

	live.OnValidate(func(next AppConfig) error {
		if next.Greeting == "" {
			return errors.New("greeting must not be empty")
		}
		return nil
	})
	live.OnChange(func(old, next AppConfig) {
		fmt.Printf("greeting changed from %q to %q\n", old.Greeting, next.Greeting)
	})

	fmt.Println(live.Set(AppConfig{Greeting: "", Concurrency: 1, ChunkSize: 1}))
	fmt.Println(live.Set(AppConfig{Greeting: "hi", Concurrency: 1, ChunkSize: 1}))
	fmt.Println(live.Get().Greeting)

	// Output:
	// greeting must not be empty
	// greeting changed from "hello" to "hi"
	// <nil>
	// hi
}

func ExamplePool_SetWorkers() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []int) error {
		return nil
	})
	fmt.Println(pool.Settings().Workers)

	pool.SetWorkers(10)
	fmt.Println(pool.Settings().Workers)

	pool.SetWorkers(2)
	fmt.Println(pool.Settings().Workers)

	pool.Shutdown(context.Background())

	// Output:
	// 1
	// 10
	// 2
}

func ExamplePool_Apply() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []int) error {
		return nil
	})

	settings := laborunion.DefaultSettings()
	settings.Workers = 4
	settings.QueueSize = 100
	settings.BatchSize = 20
	settings.BatchLinger = 50 * time.Millisecond
	settings.BatchTimeout = time.Minute
	settings.Retries = 5
	settings.RetryBackoff = 20 * time.Millisecond
	settings.RetryBackoffMax = time.Second

	fmt.Println(pool.Apply(settings))

	settings.BatchSize = 0
	fmt.Println(pool.Apply(settings))
	fmt.Println(pool.Settings().BatchSize)

	pool.Shutdown(context.Background())

	// Output:
	// <nil>
	// laborunion: invalid value: batch size must be at least 1, got 0
	// 20
}

func ExamplePool_SetWorker() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		fmt.Println("v1:", tasks)
		return nil
	})

	pool.Submit(context.Background(), "a")
	pool.Wait(context.Background())

	pool.SetWorker(func(ctx context.Context, tasks []string) error {
		fmt.Println("v2:", tasks)
		return nil
	})

	pool.Submit(context.Background(), "b")
	pool.Shutdown(context.Background())

	// Output:
	// v1: [a]
	// v2: [b]
}

func ExamplePool_TrySubmit() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		return nil
	})
	pool.SetWorkers(0)
	pool.SetQueueSize(2)

	fmt.Println(pool.TrySubmit("a"))
	fmt.Println(pool.TrySubmit("b"))
	fmt.Println(pool.TrySubmit("c"))

	pool.SetWorkers(1)
	fmt.Println(pool.Shutdown(context.Background()))

	// Output:
	// <nil>
	// <nil>
	// laborunion: queue is full
	// <nil>
}

func ExamplePool_SetBatchSize() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []int) error {
		fmt.Println(tasks)
		return nil
	})
	pool.SetWorkers(0)
	pool.SetQueueSize(10)
	pool.SetBatchSize(3)
	pool.SetBatchLinger(100 * time.Millisecond)

	for i := range 7 {
		pool.Submit(context.Background(), i)
	}

	pool.SetWorkers(1)
	pool.Shutdown(context.Background())

	// Output:
	// [0 1 2]
	// [3 4 5]
	// [6]
}

func ExamplePool_SetRetries() {
	attempts := 0

	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		attempts++
		fmt.Println("attempt", attempts)
		if attempts < 3 {
			return errors.New("not yet")
		}
		return nil
	})
	pool.OnSuccess(func(tasks []string) {
		fmt.Println("succeeded:", tasks)
	})
	pool.SetRetries(5)
	pool.SetRetryBackoff(20 * time.Millisecond)

	pool.Submit(context.Background(), "a")
	pool.Shutdown(context.Background())

	// Output:
	// attempt 1
	// attempt 2
	// attempt 3
	// succeeded: [a]
}

func ExamplePermanent() {
	attempts := 0

	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		attempts++
		return laborunion.Permanent(errors.New("malformed task"))
	})
	pool.OnFailure(func(tasks []string, err error) {
		fmt.Println("failed:", tasks, err)
		fmt.Println("permanent:", errors.Is(err, laborunion.ErrPermanent))
	})
	pool.SetRetries(5)

	pool.Submit(context.Background(), "a")
	pool.Shutdown(context.Background())

	fmt.Println("attempts:", attempts)

	// Output:
	// failed: [a] malformed task
	// permanent: true
	// attempts: 1
}

func ExampleTaskErrors() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		failed := laborunion.TaskErrors{}
		for i, task := range tasks {
			if task == "bad" {
				failed[i] = laborunion.Permanent(errors.New("cannot process"))
			}
		}
		return failed
	})
	pool.OnSuccess(func(tasks []string) {
		fmt.Println("succeeded:", tasks)
	})
	pool.OnFailure(func(tasks []string, err error) {
		fmt.Println("failed:", tasks, err)
	})
	pool.SetWorkers(0)
	pool.SetQueueSize(3)
	pool.SetBatchSize(3)

	pool.Submit(context.Background(), "a")
	pool.Submit(context.Background(), "bad")
	pool.Submit(context.Background(), "c")

	pool.SetWorkers(1)
	pool.Shutdown(context.Background())

	// Output:
	// succeeded: [a c]
	// failed: [bad] cannot process
}

func ExamplePool_SetBatchTimeout() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	pool.OnFailure(func(tasks []string, err error) {
		fmt.Println("failed:", tasks, err)
	})
	pool.SetBatchTimeout(10 * time.Millisecond)
	pool.SetRetries(0)

	pool.Submit(context.Background(), "a")
	pool.Shutdown(context.Background())

	fmt.Println("timeouts:", pool.Stats().Timeouts)

	// Output:
	// failed: [a] context deadline exceeded
	// timeouts: 1
}

func ExamplePool_OnFailure() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		if tasks[0] == "bad" {
			return errors.New("cannot process")
		}
		return nil
	})
	pool.OnBatch(func(tasks []string) {
		fmt.Println("about to run:", tasks)
	})
	pool.OnSuccess(func(tasks []string) {
		fmt.Println("succeeded:", tasks)
	})
	pool.OnFailure(func(tasks []string, err error) {
		fmt.Println("failed:", tasks, err)
	})
	pool.SetRetries(0)

	pool.Submit(context.Background(), "good")
	pool.Submit(context.Background(), "bad")
	pool.Shutdown(context.Background())

	// Output:
	// about to run: [good]
	// succeeded: [good]
	// about to run: [bad]
	// failed: [bad] cannot process
}

func ExamplePool_OnWorkerStart() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		return nil
	})
	pool.OnWorkerStart(func() {
		fmt.Println("worker started")
	})
	pool.OnWorkerStop(func() {
		fmt.Println("worker stopped")
	})

	pool.SetWorkers(3)
	pool.Shutdown(context.Background())

	// Unordered output:
	// worker started
	// worker started
	// worker stopped
	// worker stopped
	// worker stopped
}

func ExamplePanicError() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		panic("boom")
	})
	pool.OnFailure(func(tasks []string, err error) {
		if panicErr, ok := err.(*laborunion.PanicError); ok {
			fmt.Println("recovered:", panicErr.Value)
		}
		fmt.Println(err)
	})
	pool.SetRetries(0)

	pool.Submit(context.Background(), "a")
	pool.Shutdown(context.Background())

	// Output:
	// recovered: boom
	// laborunion: worker panicked: boom
}

func ExamplePool_Shutdown() {
	started := make(chan struct{})

	pool, _ := laborunion.New(func(ctx context.Context, tasks []string) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	pool.OnFailure(func(tasks []string, err error) {
		fmt.Println(tasks, err)
	})
	pool.SetQueueSize(10)

	pool.Submit(context.Background(), "in progress")
	<-started
	pool.Submit(context.Background(), "still queued")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	fmt.Println(pool.Shutdown(ctx))
	pool.Wait(context.Background())

	// Unordered output:
	// [in progress] context canceled
	// [still queued] laborunion: aborted by shutdown
	// context deadline exceeded
}

func ExamplePool_Stats() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []int) error {
		return nil
	})
	pool.SetWorkers(0)
	pool.SetQueueSize(5)

	for i := range 3 {
		pool.Submit(context.Background(), i)
	}
	stats := pool.Stats()
	fmt.Println(stats.Submitted, stats.Queued, stats.Succeeded)

	pool.SetWorkers(1)
	pool.Wait(context.Background())

	stats = pool.Stats()
	fmt.Println(stats.Submitted, stats.Queued, stats.Succeeded)

	pool.Shutdown(context.Background())

	// Output:
	// 3 3 0
	// 3 0 3
}

func Example_errors() {
	pool, _ := laborunion.New(func(ctx context.Context, tasks []int) error {
		return nil
	})

	err := pool.SetBatchSize(0)
	fmt.Println(err)
	fmt.Println(errors.Is(err, laborunion.ErrInvalid))

	pool.Shutdown(context.Background())

	fmt.Println(pool.Submit(context.Background(), 1))
	fmt.Println(pool.SetWorkers(2))

	// Output:
	// laborunion: invalid value: batch size must be at least 1, got 0
	// true
	// laborunion: pool is closed
	// laborunion: pool is closed
}
