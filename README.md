[![GoDoc](https://godoc.org/github.com/didip/laborunion?status.svg)](http://godoc.org/github.com/didip/laborunion)
[![license](http://img.shields.io/badge/license-MIT-red.svg?style=flat)](https://raw.githubusercontent.com/didip/laborunion/master/LICENSE)

## laborunion

It's a worker pool library: a bounded queue, a resizable set of workers, batching, and retries.

Requires Go 1.27 or newer.


## Five Minute Tutorial

```go
package main

import (
    "context"
    "fmt"

    "github.com/didip/laborunion"
)

func main() {
    // 1. Configure worker pool
    pool, err := laborunion.New(func(ctx context.Context, tasks []int) error {
        for _, task := range tasks {
            fmt.Printf("Running a task: %v\n", task)
        }
        return nil
    })
    if err != nil {
        panic(err)
    }

    pool.SetWorkerCount(5)

    // 2. Send tasks
    for i := range 10 {
        pool.Submit(context.Background(), i)
    }

    // 3. Drain the queue and stop the workers
    pool.Shutdown(context.Background())
}
```

## Guarantees

1. Every task accepted by `Submit` or `TrySubmit` ends in exactly one call of either the success hook or the failure hook.

2. Changing any setting while the pool is running never loses a task.

3. After `Shutdown` returns `nil`, the pool has no goroutines left.

4. Memory is bounded by the queue size plus workers × batch size.


## Features

1. Able to dynamically resize number of workers.

    ```go
    pool.SetWorkerCount(5)
    pool.SetWorkerCount(10)
    pool.SetWorkerCount(2)
    ```

    Extra workers start immediately. Surplus workers stop after finishing the batch they are working on.

2. Backpressure.

    ```go
    pool.SetQueueSize(100)

    // Blocks while the queue is full.
    err := pool.Submit(ctx, task)

    // Never blocks. Returns false when the queue is full.
    ok := pool.TrySubmit(task)
    ```

    The default queue size is 1.

3. Batching.

    ```go
    pool.SetBatchSize(20)
    pool.SetBatchLinger(100 * time.Millisecond)
    ```

    The worker function receives up to 20 tasks at once. A partial batch is processed after the linger time has passed, when the queue is full, or when the pool shuts down.

4. Configurable retries.

    ```go
    pool.SetRetries(5)
    pool.SetRetryBackoff(20 * time.Millisecond)
    ```

    A failed batch gets 5 more attempts, with a random sleep of up to 20ms between attempts. The whole batch is retried, so the worker function should be safe to run twice on the same tasks.

5. Panics in the worker function are recovered and reported as `*laborunion.PanicError`, which carries the panic value and the stack.

6. Waiting and shutting down.

    ```go
    // Blocks until the queue is empty and no batch is being processed.
    // The pool stays usable.
    pool.Wait(ctx)

    // Stops accepting tasks, drains the queue, and stops the workers.
    pool.Shutdown(ctx)
    ```

    If the context given to `Shutdown` ends before the queue is drained, the context passed to the worker function is cancelled and the tasks still queued are reported to the failure hook with `laborunion.ErrAborted`.

7. Various hooks for logging or other purposes.

    ```go
    pool, err := laborunion.New(
        worker,
        laborunion.WithOnBatch(func(tasks []int) {
            fmt.Printf("DEBUG: About to run %v tasks.\n", len(tasks))
        }),
        laborunion.WithOnSuccess(func(tasks []int) {
            fmt.Printf("INFO: Tasks succeeded: %v\n", tasks)
        }),
        laborunion.WithOnFailure(func(tasks []int, err error) {
            fmt.Printf("ERROR: Tasks failed: %v, error: %v\n", tasks, err)
        }),
        laborunion.WithOnWorkerStart[int](func() {
            fmt.Printf("DEBUG: Launched a new worker.\n")
        }),
        laborunion.WithOnWorkerStop[int](func() {
            fmt.Printf("DEBUG: Stopped a worker.\n")
        }),
    )
    ```

    Hooks run on the worker's goroutine. A panic inside a hook is not recovered.

8. No external libraries used.


## My other Go libraries

* [Tollbooth](https://github.com/didip/tollbooth): Simple middleware to rate-limit HTTP requests.

* [Gomet](https://github.com/didip/gomet): Simple HTTP client & server long poll library for Go.

* [Stopwatch](https://github.com/didip/stopwatch): A small library to measure latency of things. Useful if you want to report latency data to Graphite.
