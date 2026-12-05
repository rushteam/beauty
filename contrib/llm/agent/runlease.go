package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const defaultRunLeaseTTL = 30 * time.Second

// activeRuns 记录本进程正在执行的 run:runID → *activeRun,供 Runner.Cancel 即时取消。
var activeRuns sync.Map

type activeRun struct{ cancel context.CancelCauseFunc }

func trackRun(runID string, cancel context.CancelCauseFunc) func() {
	h := &activeRun{cancel: cancel}
	activeRuns.Store(runID, h)
	return func() { activeRuns.CompareAndDelete(runID, h) }
}

// Cancel 请求停止正在执行的 run,run 以包装了 ErrRunCancelRequested 的错误结束。
//   - run 在本进程执行:立即取消;
//   - 否则 Store 实现 RunCanceler 时写入取消标记,持有租约的副本在下次续约
//     (至多 RunLeaseTTL/3 后)停止;
//   - 都找不到时返回 ErrRunNotActive。暂停中的 run 不在执行,不需要取消——不再 Continue 即可。
func (r *Runner) Cancel(ctx context.Context, runID string) error {
	if v, ok := activeRuns.Load(runID); ok {
		v.(*activeRun).cancel(ErrRunCancelRequested)
		return nil
	}
	r.ensureStore()
	canceler, ok := r.Store.(RunCanceler)
	if !ok {
		return ErrRunNotActive
	}
	if err := canceler.RequestCancel(ctx, runID); err != nil {
		if errors.Is(err, ErrLeaseLost) {
			return ErrRunNotActive
		}
		return err
	}
	return nil
}

// claimRun 返回 run 的执行 context,并登记到 activeRuns 以支持 Cancel。返回的 release 可重复调用。
// Store 实现 RunCoordinator 时同时申领并自动续约排他租约;否则只做本地登记。
//
// 续约约束:
//   - 本地到期时间按"发出请求的时刻 + ttl"计算,比 Store 返回的 ExpiresAt 保守,
//     且不受副本间时钟偏差影响;每次 Renew 都以它为 deadline,到期即取消 run,
//     避免 Renew 卡住时本副本继续执行、而其他副本已接管造成双跑;
//   - Renew 返回 ErrLeaseLost 立即停止;其他错误视为瞬时故障,到期前继续重试;
//   - Renew 返回 CancelRequested 时以 ErrRunCancelRequested 停止。
//
// leaseCtx 的 cancel cause 是 ErrLeaseLost 或 ErrRunCancelRequested,见 leaseStopCause。
func (r *Runner) claimRun(ctx context.Context, runID string) (context.Context, func(), error) {
	coordinator, ok := r.Store.(RunCoordinator)
	if !ok {
		runCtx, cancel := context.WithCancelCause(ctx)
		untrack := trackRun(runID, cancel)
		return runCtx, sync.OnceFunc(func() {
			untrack()
			cancel(nil)
		}), nil
	}
	ttl := r.RunLeaseTTL
	if ttl <= 0 {
		ttl = defaultRunLeaseTTL
	}
	owner := r.Name
	if owner == "" {
		owner = "runner"
	}
	owner += ":" + newRunID()
	sentAt := time.Now()
	lease, err := coordinator.Claim(ctx, runID, owner, ttl)
	if err != nil {
		return nil, nil, err
	}
	expiry := sentAt.Add(ttl)

	leaseCtx, cancel := context.WithCancelCause(ctx)
	untrack := trackRun(runID, cancel)
	done := make(chan struct{})
	var leaseMu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		interval := ttl / 3
		if interval <= 0 {
			interval = time.Millisecond
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		expired := time.NewTimer(time.Until(expiry))
		defer expired.Stop()
		for {
			select {
			case <-done:
				return
			case <-leaseCtx.Done():
				return
			case <-expired.C:
				cancel(ErrLeaseLost)
				return
			case <-ticker.C:
			}
			leaseMu.Lock()
			current := lease
			leaseMu.Unlock()
			sentAt := time.Now()
			renewCtx, stop := context.WithDeadline(leaseCtx, expiry)
			renewed, err := coordinator.Renew(renewCtx, runID, current, ttl)
			stop()
			switch {
			case err == nil:
				leaseMu.Lock()
				lease = renewed
				leaseMu.Unlock()
				if renewed.CancelRequested {
					cancel(ErrRunCancelRequested)
					return
				}
				expiry = sentAt.Add(ttl)
				expired.Reset(time.Until(expiry))
			case errors.Is(err, ErrLeaseLost):
				cancel(ErrLeaseLost)
				return
			case !time.Now().Before(expiry):
				cancel(ErrLeaseLost)
				return
			}
		}
	}()
	release := sync.OnceFunc(func() {
		untrack()
		close(done)
		cancel(nil)
		wg.Wait()
		leaseMu.Lock()
		current := lease
		leaseMu.Unlock()
		if err := coordinator.Release(context.WithoutCancel(ctx), runID, current); err != nil &&
			err != ErrLeaseLost {
			// Release 的失败不能覆盖本轮结果；调用方可从后端日志发现基础设施故障。
			_ = err
		}
	})
	return leaseCtx, release, nil
}

// leaseStopCause 返回 run 因租约停止的原因(ErrLeaseLost / ErrRunCancelRequested);
// 调用方自己取消或未停止时返回 nil。
func leaseStopCause(parent, leaseCtx context.Context) error {
	if parent.Err() != nil {
		return nil
	}
	cause := context.Cause(leaseCtx)
	if errors.Is(cause, ErrLeaseLost) || errors.Is(cause, ErrRunCancelRequested) {
		return cause
	}
	return nil
}

func leaseError(runID string, err error) RunOutcome {
	return outcomeError(runID, nil, nil, fmt.Errorf("agent: claim run %q: %w", runID, err))
}
