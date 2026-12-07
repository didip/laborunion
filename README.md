[![Go Reference](https://pkg.go.dev/badge/github.com/didip/laborunion.svg)](https://pkg.go.dev/github.com/didip/laborunion)
[![Test](https://github.com/didip/laborunion/actions/workflows/test.yml/badge.svg)](https://github.com/didip/laborunion/actions/workflows/test.yml)
[![license](http://img.shields.io/badge/license-MIT-red.svg?style=flat)](https://raw.githubusercontent.com/didip/laborunion/master/LICENSE)

## laborunion

It's a worker pool library that adapts while it runs: a bounded queue, a resizable set of workers, batching, retries, and live config without restart.

Requires Go 1.27 or newer. One external library is used: [fsnotify](https://github.com/fsnotify/fsnotify), to notice when a config file changes.

Every Go code block in this README is a copy of code in [example_test.go](example_test.go). `go test` compiles all of them, checks the output shown, and fails when a block here no longer matches.


## Why

A channel and a few goroutines make a fine worker pool, until the program has to keep running while something about it changes.

* **Most pools are sized once, at startup.** Changing the number of workers, the batch size or the retry policy means a restart, and a restart means dropping or replaying whatever was in progress.

* **Changing things by hand is where tasks get lost.** Resizing a channel, stopping a worker that holds half a batch, or shutting down while producers are still sending are all easy to get wrong, and the failure is silent: a task that simply never ran.

* **Config usually lives outside the code.** The numbers that tune a pool sit in a file or a config service, next to the values the worker itself needs. Someone should be able to edit that file and have the running program follow.

laborunion is built around that last sentence. The idea is borrowed from Erlang, where a system is expected to stay up for years and be tuned and fixed while it runs:

* Every setting can change while tasks are flowing, and no task is lost when it does.

* The worker function itself can be swapped between batches.

* Your config can be any type and come from any source. A change is checked first, then applied everywhere or nowhere, so a bad edit never replaces a working config.

* Every accepted task ends in exactly one outcome, success or failure, that your code is told about.

What it does not try to be:

* **It is not Erlang.** Go cannot load new code into a running program or kill a goroutine from outside. The worker function you swap in must already be compiled into the binary. A worker function that ignores its context cannot be stopped; the pool can only cancel that context and report the worker as overdue.

* **It is not the fastest pool.** Correctness comes first: tasks pass through one lock. Measured against a bare channel, that costs 0.3 to 0.6 microseconds per task without batching and 0.1 to 0.2 microseconds with it. See [Performance](#performance). That is nothing next to a network call and too much for tiny CPU-only tasks.

* **It is not needed for fixed workloads.** If the concurrency is known up front and never changes, a channel or `errgroup` is simpler.


## Five Minute Tutorial

```go
package main

import (
    "context"
    "fmt"

    "github.com/didip/laborunion"
)

func main() {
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
}
```

`Shutdown` drains the queue and stops the workers, so all 10 tasks have run by the time it returns.


## Rules

The same rules hold across the whole library.

1. **A new pool runs with `DefaultSettings()`.** That includes 1 worker, so a new pool processes tasks without further setup.

2. **An invalid argument is rejected, never adjusted.** The error wraps `laborunion.ErrInvalid` and nothing changes.

3. **Every operation reports failure as an error.**

4. **After `Shutdown`, every call that would change a pool returns `laborunion.ErrClosed`.**

5. **One name per concept.** Each field of `Settings` has a setter of the same name: `Workers` and `SetWorkers`, `BatchSize` and `SetBatchSize`. `Settings()` is the one way to read them, and `Stats()` is the one way to read what the pool has done.

6. **Hooks work the same everywhere.** A hook is a function registered with an `On` method. A hook is added to the ones already registered, hooks run in registration order, and a hook sees only what happens after it was registered.

7. **A config change is applied everywhere or nowhere.**


## Guarantees

1. Every task accepted by `Submit` or `TrySubmit` ends in exactly one call of either the success hooks or the failure hooks.

2. Changing any setting while the pool is running never loses a task.

3. A bad config never replaces a good one.

4. After `Shutdown` returns `nil`, the pool has no goroutines left.

5. Memory is bounded by the queue size plus workers × batch size.


## Live Config

Your config can be any type. The library never looks inside it; you supply one function that maps it to the pool's settings.

The examples in this section share this config type and these two functions:

```go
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
```

`appSettings` returns the full desired state. It starts from `DefaultSettings()` and overrides what the config controls.

### Binding a pool to a config

```go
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
```

Output:

```
2 10
hello alice
8 50
goodbye alice
laborunion: invalid value: workers must not be negative, got -1
goodbye 8
```

* `Bind` applies the current config immediately, then again on every change.

* The worker function calls `live.Get()` at the top of each batch, so its own behaviour changes live too.

* The last `Set` maps to an invalid number of workers. It is rejected before anything changes: the config and the pool both stay as they were.

* Several pools can be bound to the same `Live`, each with its own settings function.

### Validating a config

```go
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
```

Output:

```
greeting must not be empty
greeting changed from "hello" to "hi"
<nil>
hi
```

* `OnValidate` hooks run first. If any returns an error, `Set` returns it and nothing changes.

* `OnChange` hooks run after the swap, one at a time. They must not call `Set`, `OnValidate`, `OnChange` or `Bind`.

* The config is shared by all readers. Treat maps and slices inside it as read-only.

### Any shape of config

The config type is yours, so it can be nested, hold maps and lists, and drive several pools at once. Here one config holds a map of pools, and each pool picks its own entry:

```go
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
```

Output:

```
2 10 4 1
8 50 4 1
laborunion: invalid value: batch size must be at least 1, got 0
8 4
```

* The first `Set` changes only the `email` entry, so only that pool changes.

* The last `Set` drops the `sms` entry. That maps to invalid settings for the `sms` pool, so the whole config is rejected and both pools stay as they were.

* Values the pools do not use, such as credentials or feature flags, can sit in the same type. The worker function reads them with `live.Get()`.

What the library needs from you is the decode function and one settings function per pool. Beyond that there are two limits:

* `NewFileSource` reads one file. A config spread over several files needs a fetch function of your own that reads them all, passed to `NewPollSource` or `NewChannelSource`.

* A `Live` holds one type. Unrelated configs go in separate `Live` values, each with its own source.

### Reloading from a file

```go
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
```

Edit `app.json` and the pool adapts right away:

```json
{"greeting": "hello", "concurrency": 8, "chunk_size": 50}
```

* The format is your choice. The decode function is any `func([]byte) (C, error)`: JSON, YAML, TOML, or your own. The library ships no decoder.

* The file is read as soon as the operating system reports a change in its directory, and at least once per interval. The interval covers filesystems that report no changes, such as some network mounts.

* A file replaced by renaming another one over it, or through a symbolic link as Kubernetes does, is picked up as well.

* The file is decoded only when its bytes changed.

* A file that cannot be read, decoded or validated is reported to the `OnError` hooks. The current config stays in place and watching continues.

* An error identical to the previous one is not reported again until a config was applied in between.

* After a change is reported, the file is read 50ms later, so that an editor that writes in several steps is read once, when it is done.

* `Watch` blocks until its context ends, so run it on its own goroutine.

This example is compiled by `go test` but not run, because it needs a real `app.json`.

### Reloading on a signal

`NewChannelSource` fetches once at the start and again every time a channel delivers a value. The channel can carry anything; here it carries `SIGHUP`:

```go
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
```

Output:

```
hello
goodbye
```

The example puts the signal on the channel itself; in a running program `kill -HUP` does that.

### Other sources

`NewPollSource` takes any function that fetches bytes, for example from an HTTP endpoint or a key-value store:

```go
fetch := func(ctx context.Context) ([]byte, error) {
    return []byte(`{"greeting": "hi", "concurrency": 3, "chunk_size": 5}`), nil
}

source, err := laborunion.NewPollSource(fetch, decodeAppConfig, 5*time.Second)
if err != nil {
    panic(err)
}

config, err := source.Next(context.Background())
fmt.Printf("%+v %v\n", config, err)
```

Output:

```
{Greeting:hi Concurrency:3 ChunkSize:5} <nil>
```

For anything else, implement `Source`:

```go
type Source[C any] interface {
    Next(ctx context.Context) (C, error)
}
```

`Next` blocks until a new config is available, a read or decode attempt failed, or the context ends.

One `Live` can be watched from several sources at once, each with its own `Watch`.


## Features

1. Able to dynamically resize number of workers.

    ```go
    pool, _ := laborunion.New(func(ctx context.Context, tasks []int) error {
        return nil
    })
    fmt.Println(pool.Settings().Workers)

    pool.SetWorkers(10)
    fmt.Println(pool.Settings().Workers)

    pool.SetWorkers(2)
    fmt.Println(pool.Settings().Workers)

    pool.Shutdown(context.Background())
    ```

    Output:

    ```
    1
    10
    2
    ```

    Extra workers start immediately. Surplus workers stop after finishing the batch they are working on. Zero workers pauses the pool.

2. Change every setting at once.

    ```go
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
    ```

    Output:

    ```
    <nil>
    laborunion: invalid value: batch size must be at least 1, got 0
    20
    ```

    Either all values are applied or, if any of them is invalid, none are.

3. Swap the worker function while the pool is running.

    ```go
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
    ```

    Output:

    ```
    v1: [a]
    v2: [b]
    ```

    A batch that already started keeps the function it started with, including for its retries.

4. Backpressure.

    ```go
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
    ```

    Output:

    ```
    <nil>
    <nil>
    laborunion: queue is full
    <nil>
    ```

    `TrySubmit` never blocks. `Submit` blocks while the queue is full, until there is room or its context ends. Shrinking the queue below its current backlog does not drop tasks.

5. Batching.

    ```go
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
    ```

    Output:

    ```
    [0 1 2]
    [3 4 5]
    [6]
    ```

    The worker function receives up to 3 tasks at once. A partial batch is processed after the linger time has passed, when the queue is full, or when the pool shuts down.

6. Configurable retries.

    ```go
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
    ```

    Output:

    ```
    attempt 1
    attempt 2
    attempt 3
    succeeded: [a]
    ```

    A failed batch gets up to 5 more attempts. The sleep before the first retry is random, up to 20ms. That upper bound doubles with every further retry for as long as it stays within `RetryBackoffMax`. The whole batch is retried, so the worker function should be safe to run twice on the same tasks.

7. Errors that are not worth retrying.

    ```go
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
    ```

    Output:

    ```
    failed: [a] malformed task
    permanent: true
    attempts: 1
    ```

    An error made with `Permanent` fails at once, whatever the `Retries` setting. It keeps the message of the original error and matches it with `errors.Is`.

8. Failing some tasks of a batch.

    ```go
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
    ```

    Output:

    ```
    succeeded: [a c]
    failed: [bad] cannot process
    ```

    `TaskErrors` maps the index of a task in the batch to its error.

    * Tasks that are not listed succeeded and go to the success hooks.

    * Listed tasks are retried as a smaller batch, unless their error was made with `Permanent`.

    * A listed task reaches the failure hooks on its own, with its own error.

    * An empty `TaskErrors` means no task failed.

    * `TaskErrors` must be returned as is. Wrapped in another error, it is treated as one error for the whole batch.

    * An index outside the batch fails the whole batch with an error that wraps `laborunion.ErrInvalid`.

9. A time limit per attempt.

    ```go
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
    ```

    Output:

    ```
    failed: [a] context deadline exceeded
    timeouts: 1
    ```

    When an attempt runs past `BatchTimeout`, the context passed to the worker function is cancelled. A worker function that returns is retried like any other failure. One that ignores its context keeps its worker busy, and shows up in `Stats().Overdue` until it returns. `Stats().Timeouts` counts an attempt only once it has returned.

10. Hooks for logging or other purposes.

    ```go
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
    ```

    Output:

    ```
    about to run: [good]
    succeeded: [good]
    about to run: [bad]
    failed: [bad] cannot process
    ```

    Hooks run on the worker's goroutine, and the success and failure hooks receive the tasks whose outcome is final. A panic inside a hook is not recovered.

11. Hooks for workers starting and stopping.

    ```go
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
    ```

    Output, in any order:

    ```
    worker started
    worker started
    worker stopped
    worker stopped
    worker stopped
    ```

    Two workers start, not three: the pool's first worker started before the hook was registered.

12. Panics in the worker function are recovered.

    ```go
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
    ```

    Output:

    ```
    recovered: boom
    laborunion: worker panicked: boom
    ```

    A panic is treated like any other failure, so it is retried first. `PanicError` also carries the stack.

13. Waiting and shutting down.

    `Wait` blocks until the queue is empty and no batch is being processed. The pool stays usable afterwards. Features 3 and 14 use it.

    `Shutdown` stops accepting tasks, drains the queue and stops the workers. Its context limits how long the drain may take:

    ```go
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
    ```

    Output, in any order:

    ```
    [in progress] context canceled
    [still queued] laborunion: aborted by shutdown
    context deadline exceeded
    ```

    When the context ends before the queue is drained, the context passed to the worker function is cancelled, the tasks still queued are reported to the failure hooks with `laborunion.ErrAborted`, and `Shutdown` returns the context's error.

    If there are no workers left to drain the queue, the queued tasks are reported the same way and `Shutdown` returns `laborunion.ErrAborted`.

14. Inspecting a pool.

    ```go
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
    ```

    Output:

    ```
    3 3 0
    3 0 3
    ```

    `Stats()` returns a snapshot:

    | Field | Counts | Meaning |
    |---|---|---|
    | `Submitted` | tasks | accepted by `Submit` and `TrySubmit` |
    | `Succeeded` | tasks | reported to the success hooks |
    | `Failed` | tasks | reported to the failure hooks |
    | `Aborted` | tasks | the part of `Failed` that `Shutdown` gave up on while still queued |
    | `Retries` | attempts | additional attempts made after a failed one |
    | `Panics` | attempts | attempts in which the worker function panicked |
    | `Timeouts` | attempts | finished attempts that ran past `BatchTimeout` |
    | `Queued` | tasks, now | waiting in the queue |
    | `InFlight` | tasks, now | taken from the queue, batch not finished |
    | `Workers` | workers, now | currently running |
    | `Overdue` | workers, now | worker function still running after its `BatchTimeout` |

    At any moment `Submitted` equals `Succeeded` + `Failed` + `Queued` + `InFlight`. A batch is counted when it finishes, after its hooks have run.


## Settings

| Field | Setter | Default | Valid range | Zero means |
|---|---|---|---|---|
| `Workers` | `SetWorkers` | 1 | 0 or more | the pool is paused |
| `QueueSize` | `SetQueueSize` | 1 | 1 or more | not allowed |
| `BatchSize` | `SetBatchSize` | 1 | 1 or more | not allowed |
| `BatchLinger` | `SetBatchLinger` | 100ms | 0 or more | partial batches are processed immediately |
| `BatchTimeout` | `SetBatchTimeout` | 0 | 0 or more | an attempt has no time limit |
| `Retries` | `SetRetries` | 3 | 0 or more | a failed batch is not retried |
| `RetryBackoff` | `SetRetryBackoff` | 5ms | 0 or more | no sleep between attempts |
| `RetryBackoffMax` | `SetRetryBackoffMax` | 1s | 0 or more | the sleep does not grow between retries |

`Apply` sets all eight at once and `Settings()` reads them.


## Errors

```go
pool, _ := laborunion.New(func(ctx context.Context, tasks []int) error {
    return nil
})

err := pool.SetBatchSize(0)
fmt.Println(err)
fmt.Println(errors.Is(err, laborunion.ErrInvalid))

pool.Shutdown(context.Background())

fmt.Println(pool.Submit(context.Background(), 1))
fmt.Println(pool.SetWorkers(2))
```

Output:

```
laborunion: invalid value: batch size must be at least 1, got 0
true
laborunion: pool is closed
laborunion: pool is closed
```

* `laborunion.ErrInvalid`: an argument is outside its valid range. The returned error wraps it and says which value was wrong.

* `laborunion.ErrClosed`: the pool was shut down.

* `laborunion.ErrFull`: `TrySubmit` found no room in the queue.

* `laborunion.ErrAborted`: a task was still queued when `Shutdown` gave up on it.

* `laborunion.ErrPermanent`: matches an error made with `laborunion.Permanent`.

* `laborunion.TaskErrors`: returned by a worker function to fail some tasks of a batch.

* `*laborunion.PanicError`: the worker function panicked.


## Performance

Measured on an Apple M3 Max (16 cores) with Go 1.27.1. Each figure is the median of 5 runs, in nanoseconds per task, with as many submitting goroutines as cores and a queue of 1024.

Worker function that does nothing:

| Workers | Pool, batch size 1 | Pool, batch size 16 | Pool, batch size 128 | Bare channel |
|---|---|---|---|---|
| 1 | 631 | 191 | 145 | 76 |
| 4 | 532 | 163 | 140 | 40 |
| 16 | 327 | 226 | 172 | 30 |

Worker function that hashes 1 KB with SHA-256 per task, 16 workers:

| Pool, batch size 1 | Pool, batch size 16 | Bare channel |
|---|---|---|
| 849 | 232 | 332 |

Other operations:

| Operation | Nanoseconds |
|---|---|
| `TrySubmit` | 16 |
| `Live.Get`, 16 parallel readers | under 1 |
| `Apply` on a running pool | 93 |

What the numbers say:

* With a batch size of 1, the pool costs 0.3 to 0.6 microseconds more per task than a bare channel. More workers bring it down.

* Batching removes most of that. With a batch size of 16 or more the cost is 0.1 to 0.2 microseconds per task.

* With real work in the task and a batch size of 16, the pool was faster than the bare channel in this run. With a batch size of 1 it was about 2.6 times slower.

* The pool allocates once per batch, for the slice handed to the worker function.

These figures are a rough guide for other machines. To reproduce them:

```sh
go test -run '^$' -bench . -benchmem -count=5
```


## My other Go libraries

* [Tollbooth](https://github.com/didip/tollbooth): Simple middleware to rate-limit HTTP requests.

* [Gomet](https://github.com/didip/gomet): Simple HTTP client & server long poll library for Go.

* [Stopwatch](https://github.com/didip/stopwatch): A small library to measure latency of things. Useful if you want to report latency data to Graphite.
