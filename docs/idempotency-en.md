# Idempotency Primitive (pkg/store/idempotency)

> 中文版: [idempotency.md](idempotency.md)

Use one key per logical operation and reuse it for retries.

## Choosing an API

| API | Semantics | Use for |
|-----|------|------|
| `Do(key, fn)` | Coalesce in-memory calls and cache the result | Pure computations and safe retries |
| `AcquireGuard(ctx, key)` | Claim first, then commit or release atomically with that handle | Multi-instance writes and message redelivery |
| `Acquire` / `Commit` / `Release` | Key-only completion cannot distinguish successive legacy claims | Existing callers |

This example assumes that a failed `work` has produced no side effects. If the outcome is uncertain, keep the claim and reconcile with the destination first.

```go
store := idempotency.New[OrderResult](idempotency.WithTTL(10*time.Minute))
defer store.Stop()

run := func(ctx context.Context, key string, work func() (OrderResult, error)) (OrderResult, error) {
    guard, cached, err := store.AcquireGuard(ctx, key)
    if err != nil {
        return OrderResult{}, err
    }
    if cached != nil {
        return *cached, nil
    }
    result, err := work()
    if err != nil {
        return OrderResult{}, errors.Join(err, guard.Release(ctx))
    }
    return result, guard.Commit(ctx, result)
}
```

## Execution and expiry

- In memory, callers waiting for an execution that panics or a claim that gets released receive `ErrAborted`. The original panic propagates. A later call may retry. With `WithCacheErrors(true)`, `Acquire` returns cached errors.
- With `WithStore`, `Do` reads the cache, runs the function on a miss and stores the first successful result with `SetNX`. Concurrent misses can execute more than once. Reading an active claim returns `ErrConflict`. Use separate keys for computations and side effects.
- `AcquireGuard` returns a cached result or reports `ErrConflict` while another caller holds the claim. `WithTTL` applies to both the claim and the result. The timer restarts on commit. Expired, replaced or completed handles return `ErrOwnershipLost` and leave the current record intact. Observe storage failures via `WithOnStoreError`.
- Shared stores must implement `kvstore.ConditionalStore`. Memory, Redis, etcd and Consul support it. Other backends return `ErrConditionalStore`. Upgrade all instances sharing the key space before enabling guards. Older binaries cannot recognize the new marker.
- After expiry, another instance can start work. Enforce uniqueness in the destination transaction and check the outcome of a failed commit before retrying. See the [shared store example](../examples/kvstore-shared/main.go).

## HTTP and offline replay

`idempotencykey` and `offlinesync` cache responses within one process. Authenticate and authorize callers before cache lookup. Keys cover the host, method, path with query, operation ID and current identity. Without an identity, the cache uses a digest of Authorization and Cookie. Anonymous callers without credentials share a scope. Use `WithScope` to add a trusted tenant or session ID. The body is excluded, so use a new key for a changed operation. Offline replay carries the scope through context. Call `Handler.Stop()` at shutdown.

## Choosing

- "Serialize per key, but run every time" → `pkg/foundation/keyedmutex`
- "Count quota within a window" → `pkg/resilience/counter` / `ratelimit`
