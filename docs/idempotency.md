# 幂等原语 (pkg/store/idempotency)

幂等键标识一次逻辑操作。重试沿用原键，不同操作使用不同键。

## 接口选择

| API | 语义 | 适用场景 |
|-----|------|------|
| `Do(key, fn)` | 内存中合并同键并发调用，缓存结果 | 纯计算、可重试操作 |
| `AcquireGuard(ctx, key)` | 先占位，使用本次返回的句柄原子提交或释放 | 多实例写入、消息重投 |
| `Acquire` / `Commit` / `Release` | 按键结束占位，无法区分同键的两次旧式占位 | 兼容现有调用方 |

下面的示例约定 `work` 返回错误时已确认没有产生副作用。如果结果未知，保留占位并核对目标系统。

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

## 执行与过期

- 内存模式下，首次执行发生 panic 或占位被释放时，正在等待的 `Do` 调用返回 `ErrAborted`。原始 panic 继续向上传播，后续请求可重试。启用 `WithCacheErrors(true)` 后，`Acquire` 会返回已缓存的错误。
- 配置 `WithStore` 后，`Do` 先读缓存，未命中时执行函数，再用 `SetNX` 保存首个成功结果。并发未命中可能执行多次。读到活跃占位时返回 `ErrConflict`。计算与副作用操作应使用独立的键。
- `AcquireGuard` 返回缓存时直接复用，遇到有效占位时返回 `ErrConflict`。占位和结果都使用 `WithTTL`，成功提交时重新计时。过期、被替换或已经结束的句柄返回 `ErrOwnershipLost`，不会覆盖或删除新占位。存储故障可通过 `WithOnStoreError` 观察。
- 共享存储须实现 `kvstore.ConditionalStore`。内存、Redis、etcd 和 Consul 适配器已支持。其他后端返回 `ErrConditionalStore`。滚动升级时，先升级共享键空间的所有实例，再启用新接口。旧版本无法识别新占位格式。
- 占位过期后其他实例仍可开始执行。目标事务需按操作键保证唯一性。提交出错时应核对写入结果，避免盲目重试。参见[跨实例示例](../examples/kvstore-shared/main.go)。

## HTTP 与离线回放

`idempotencykey` 和 `offlinesync` 的缓存限于当前进程。请在进入缓存前完成认证和授权。缓存键包含主机、方法、路径及查询串、操作键和当前主体。无主体时按 Authorization 和 Cookie 隔离，仅存摘要。无凭据的匿名请求共享匿名范围，可用 `WithScope` 补充可信租户或会话标识。请求体不参与比较，同一范围内变更操作内容时应换键。离线回放通过上下文传递隔离范围，关闭时调用 `Handler.Stop()`。

## 选型

- 「同 key 串行但每次都要跑」→ `pkg/foundation/keyedmutex`
- 「窗口内次数配额」→ `pkg/resilience/counter` / `ratelimit`
