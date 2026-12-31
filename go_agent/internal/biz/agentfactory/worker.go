package agentfactory

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// StartWorkers 启动 worker 池 + 崩溃恢复 + 执行体心跳/清扫（在 wire cleanup 中调用 Stop）
func (u *UseCase) StartWorkers() error {
	u.workerCtx, u.stopFn = context.WithCancel(u.baseCtx)

	// ① 执行体注册 + 心跳：多副本部署时，清扫协程靠它区分「活着但空闲」
	// 与「进程已经没了，它手上的任务该收回来」
	u.registerWorker(u.workerCtx)
	if u.workers != nil && u.opt.HeartbeatInterval > 0 {
		u.wg.Add(1)
		go u.heartbeatLoop(u.workerCtx)
	}

	// ② 崩溃恢复：上个进程遗留的 running 按同一套重试策略收回重排，
	// 顺带把「入队消息丢了但库里有」的 pending 重新入队
	u.recoverInterrupted(u.workerCtx)

	// ③ 清扫协程：过期租约 / 超时任务 / 到期重试 / 失联执行体
	if u.opt.SweepInterval > 0 {
		u.wg.Add(1)
		go u.sweepLoop(u.workerCtx)
	}

	for i := 0; i < u.opt.WorkerCount; i++ {
		u.wg.Add(1)
		u.workerWG.Add(1)
		go u.workerLoop(u.workerCtx, i)
	}
	// cron 调度器：后台自动运行根 Agent（与 worker 同生命周期）
	u.startScheduler(u.workerCtx)
	return nil
}

// recoverInterrupted 启动时收回上个进程遗留的执行中任务。
//
// 不直接「running 一律改 pending」：那样崩溃循环里的任务会无限重排，
// 永远撞不到重试上限。这里与运行期清扫共用 recoverLostTask，
// 区别只是不等待退避——进程刚起来，任务应该马上继续。
func (u *UseCase) recoverInterrupted(ctx context.Context) {
	now := time.Now()
	running, err := u.repo.ListTasks(ctx, TaskFilter{Status: TaskRunning, Limit: 1000})
	if err != nil {
		u.warn("任务恢复扫描失败", "err", err)
	}
	for i := range running {
		u.recoverLostTask(ctx, &running[i], now, false)
	}
	if len(running) > 0 {
		log.Info("恢复中断任务", "count", len(running))
	}
	// retry_wait 已到期的立即重排：进程重启不必再等一轮退避
	if ids, err := u.repo.PromoteRetryWait(ctx, now, 1000); err != nil {
		u.warn("重试任务恢复失败", "err", err)
	} else {
		for _, id := range ids {
			if err := u.cache.EnqueueTask(ctx, id); err != nil {
				u.warn("恢复入队失败", "task", id, "err", err)
			}
		}
	}
	// pending 行可能因为「保存成功但入队失败」或队列随进程重启丢失而没有消息，
	// 一起重新入队（重复入队无害：认领是 CAS，抢不到直接跳过）
	pending, err := u.repo.ListTasks(ctx, TaskFilter{Status: TaskPending, Limit: 1000})
	if err != nil {
		u.warn("待执行任务扫描失败", "err", err)
		return
	}
	for _, t := range pending {
		if err := u.cache.EnqueueTask(ctx, t.ID); err != nil {
			u.warn("待执行任务入队失败", "task", t.ID, "err", err)
		}
	}
}

// Stop 硬停：取消 worker 上下文并等待退出。
// 正常停机应先调用 Drain（优雅排空），此处只作为兜底（Drain 已退出时立即返回）。
func (u *UseCase) Stop() {
	u.stopOnce.Do(func() {
		if u.stopFn != nil {
			u.stopFn()
		}
	})
	u.wg.Wait()
	u.deregisterWorker()
}

// Drain 优雅停机：立刻停止领取新任务，等待「已在执行」的任务跑完再返回。
//
// 与 Stop 的区别：Drain 期间 workerCtx 不取消，所以运行中的 LLM 调用、工具调用
// 不会被掐断；worker 只是不再从队列里取新任务。等待上限取
// max(u.opt.ShutdownTimeout, 传入 ctx 的剩余时间中更短者)，避免超过编排层的
// kill 期限（k8s terminationGracePeriod 默认 30s）。
//
// 超时后强制取消：被打断的任务保持 running 状态不写终态，下次启动由
// RequeueInterrupted 重新入队执行（不会丢任务，也不会被误标成「已取消」）。
// 可重复调用（幂等）。
func (u *UseCase) Drain(ctx context.Context) error {
	u.drainOnce.Do(func() {
		u.draining.Store(true)
		close(u.drainCh) // 唤醒阻塞在 DequeueTask 上的 worker
		// 注册表同步置 draining：运维看板能区分「扩容中」与「正在下线」
		u.setWorkerStatus(WorkerDraining)
		log.Info("开始优雅停机：停止领取新任务，等待执行中的任务完成",
			"in_flight", u.inFlight.Load(), "timeout", u.opt.ShutdownTimeout.String())
	})
	if u.workerCtx == nil { // worker 未启动
		return nil
	}

	wait := u.opt.ShutdownTimeout
	if dl, ok := ctx.Deadline(); ok {
		if remaining := time.Until(dl); remaining > 0 && remaining < wait {
			wait = remaining
		}
	}
	done := make(chan struct{})
	go func() {
		u.workerWG.Wait() // 只看 worker：调度器随 ctx 退出，不计入排空等待
		close(done)
	}()
	select {
	case <-done:
		log.Info("优雅停机完成：执行中的任务已全部结束")
		return nil
	case <-time.After(wait):
		log.Warn("优雅停机等待超时，强制中断执行中的任务（下次启动会自动重跑，不会丢任务）",
			"in_flight", u.inFlight.Load())
		u.Stop() // 取消 ctx 并等待 goroutine 退出
		return nil
	}
}

func (u *UseCase) workerLoop(ctx context.Context, idx int) {
	defer u.wg.Done()
	defer u.workerWG.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case <-u.drainCh: // 优雅停机：不再领新任务
			return
		default:
		}
		if u.draining.Load() {
			return
		}
		id, ok := u.cache.DequeueTask(ctx, time.Second)
		if !ok {
			continue
		}
		// 已出队的任务必须跑完：消息已被消费，跳过会留下孤儿任务（只能等下次启动恢复）
		u.inFlight.Add(1)
		u.claimAndRun(ctx, id)
		u.inFlight.Add(-1)
	}
}

// claimAndRun 认领并执行任务
func (u *UseCase) claimAndRun(ctx context.Context, id uint64) {
	t, err := u.repo.GetTask(ctx, id)
	if err != nil || t == nil {
		u.warn("任务读取失败", "task", id, "err", err)
		return
	}
	if t.Status != TaskPending {
		return // 已被其他 worker 处理/已取消
	}
	def, err := u.repo.GetDef(ctx, t.AgentDefID)
	if err != nil || def == nil {
		t.Status = TaskFailed
		t.ErrorMsg = "Agent 定义不存在或已删除"
		t.FinishedAt = time.Now()
		// pending → failed 走 CAS：期间可能已被用户取消（已归档进历史表），
		// 这里若无条件写终态会把它从「取消」改成「失败」
		if ok, terr := u.repo.TransitionTask(u.baseCtx, t.ID, []string{TaskPending}, t); terr != nil || !ok {
			if terr != nil {
				u.warn("任务终态落库失败", "task", t.ID, "err", terr)
			}
		}
		return
	}
	if _, err := u.executeTaskNow(ctx, t, def); err != nil {
		// 锁被其他节点持有：不视为失败，任务由持有者执行；
		// 停机打断属预期（任务已保留 running 待重跑），不打错误日志
		if !errors.Is(err, ErrTaskLockBusy) && !(u.draining.Load() && errors.Is(err, context.Canceled)) {
			u.warn("任务执行失败", "task", id, "err", err)
		}
	}
}

// acquireTaskLock 获取任务执行 Redlock，返回释放函数。
// lock 未装配（单测场景）时直接放行；获取失败返回 ErrTaskLockBusy。
// 成功后启动续期协程：TTL/3 周期续约，长任务不会被锁过期误伤。
func (u *UseCase) acquireTaskLock(ctx context.Context, taskID uint64) (func(), error) {
	if u.lock == nil {
		return func() {}, nil
	}
	token, ok := u.lock.Acquire(ctx, taskID, u.opt.LockTTL)
	if !ok {
		return nil, fmt.Errorf("%w: task %d", ErrTaskLockBusy, taskID)
	}
	ttl := u.opt.LockTTL
	// 续期协程：锁持有期间周期性 Extend，ctx 结束即停
	renewCtx, stopRenew := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(ttl / 3)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				u.lock.Extend(renewCtx, taskID, token, ttl)
			}
		}
	}()
	release := func() {
		stopRenew()
		wg.Wait()
		u.lock.Release(context.WithoutCancel(ctx), taskID, token)
	}
	return release, nil
}
