# AGENTS.md — pkg/cli/loader

This package implements concurrent cluster resource loading for the Kyverno CLI (`ClusterLoader` and `WorkerPool`), fetching Kubernetes resources matching policy match constraints with configurable batch sizes, timeouts, and concurrency.

## Architecture and Execution Flow

1. **Loader Initialization (`NewClusterLoader`, `LoadResourcesConcurrent`)**:
   - `LoadResourcesConcurrent` creates a `ClusterLoader` with the specified dynamic client and `ResourceOptions`.
   - Bounded by a parent context whose cancellation is deferred through `resourceLoader.Close(cancel)`.

2. **Task Creation (`createLoadingTasks`)**:
   - Discovers API group/version/resource mappings via the client REST mapper.
   - Builds independent `LoadTask` specifications configured with paginated list limits (`ListOptions.Limit = BatchSize`) and namespace constraints.

3. **Task Execution and Result Collection (`executeTasks`, `WorkerPool`)**:
   - Tasks are dispatched to `WorkerPool.SubmitTask`.
   - Results are streamed through `WorkerPool.GetResults()`.
   - `executeTasks` collects results using a reusable `time.Timer` initialized with `resourceOptions.Timeout`.

## Worker Pool Lifecycle and Shutdown Contract

- **Worker Context and Cancellation**:
  - `WorkerPool` workers run under a managed cancellable context (`wp.ctx`, `wp.cancel`).
  - Active Kubernetes list operations (`task.Client.List(ctx, ...)`) receive this context and are immediately aborted when cancellation is triggered.
- **Graceful, Idempotent, and Race-Safe Shutdown**:
  - `WorkerPool.Close(cancel)` invokes the caller's `cancel()` callback (even if the pool was already closed by an earlier `Close(nil)`), and executes a one-time (`sync.Once`) two-phase shutdown:
    1. Under `wp.mu.Lock()`, it captures `wp.cancel` and marks the pool closed (`wp.closed = true`), releases `wp.mu.Unlock()`, and invokes `wpCancel()` (so callbacks run without holding `wp.mu` and can safely re-enter `WorkerPool`, such as `wp.Close(wp.Cancel)`).
    2. It waits for in-flight workers (`wp.wg.Wait()`) and any blocked submitters (`wp.submitWg.Wait()`), then closes and drains `taskQueue` before closing `resultChan` so no task or client reference can be stranded after `Close`.
  - When a worker's `processTask` finishes after `wp.ctx` is canceled, it performs a non-blocking send to `resultChan` so canceled tasks deterministically deliver their result when buffer capacity is available without blocking `Close()`.
  - `SubmitTask` attempts a fast-path cancellation check and non-blocking enqueue to `taskQueue` while holding `wp.mu.RLock()`; if the queue is full, it registers with `wp.submitWg.Add(1)`, releases `wp.mu.RUnlock()`, and performs a backpressure- and cancellation-aware send (`select` on `wp.taskQueue <- task`, `ctx.Done()`, and `wp.ctx.Done()`), safely handling `nil` `wp.ctx` in test-constructed pools.
  - `ClusterLoader` is one-shot: `LoadResources` may be called at most once per instance. On caller cancellation or timeout in `executeTasks`, outstanding submission and worker pool execution are canceled and closed before returning so late results cannot leak.

## Timeout and Partial Result Contract

- **Caller Timeout & Timer Reuse**:
  - `NewClusterLoader` preserves positive caller-supplied `ResourceOptions.Timeout` values and defaults non-positive values (`<= 0`) to `5 * time.Minute`.
  - Result collection in `executeTasks` uses a single `time.Timer` reset upon each received result. This bounds silence between consecutive results without accumulating timer allocations.
- **`ContinueOnError` Behavior**:
  - When `ContinueOnError` is `false`: A timeout or closed `resultChan` while awaiting task results immediately returns an error.
  - When `ContinueOnError` is `true`: A timeout or closed `resultChan` breaks the result collection loop immediately via a labeled break (`break CollectResults`), returning all partial results collected up to that point rather than waiting sequentially or reading zero-value results.
