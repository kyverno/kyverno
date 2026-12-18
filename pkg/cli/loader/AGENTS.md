# AGENTS.md — `pkg/cli/loader`

Notes for working in the CLI concurrent resource loader package:

- `WorkerPool.SubmitTask` is lossless under backpressure: when `taskQueue` is full, it blocks until queue space becomes available, `ctx` is canceled, or `Close` is called.
- Callers **must** submit tasks from a separate goroutine while concurrently draining `GetResults()` (as `ClusterLoader.executeTasks` does with `submitCtx`/`submitWG`). Submitting all tasks synchronously before reading results will deadlock whenever `len(tasks) > QueueSize`.
- `ClusterLoader.executeTasks` resets its wait timer to `cl.resourceOptions.Timeout` after each received result, and returns an error if the wait times out (`context.DeadlineExceeded`) or `GetResults()` closes before all expected results arrive (even when `ContinueOnError` is true).
- `WorkerPool.Close` is idempotent (`sync.Once`): it invokes the supplied cancel func if non-nil, cancels the pool context, closes `done`, waits for all worker goroutines to exit (`wg.Wait()`), and then closes `resultChan`.
