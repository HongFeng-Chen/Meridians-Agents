package agentfactory

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"go_agent/internal/pkg/budget"
	"go_agent/internal/pkg/identity"
	"go_agent/internal/pkg/trace"
)

// RunOnce 同步执行一次 Agent（评测 harness 的被测入口）：建一条独立任务记录并内联执行，
// 返回最终答案。trace 事件 / LLM 调用记录正常落库，链路可查。
func (u *UseCase) RunOnce(ctx context.Context, agentKey, input string) (string, error) {
	def, err := u.loadDefByKey(ctx, agentKey)
	if err != nil {
		return "", err
	}
	if !def.Enabled {
		return "", fmt.Errorf("%w: Agent「%s」已停用", ErrInvalidTask, def.Name)
	}
	t := &Task{
		AgentDefID: def.ID,
		AgentKey:   def.AgentKey,
		Title:      truncateRunes(input, 80),
		Input:      input,
		Status:     TaskPending,
		UserID:     identity.UserID(ctx),   // 试运行同样归属当前请求用户
		TenantID:   identity.TenantID(ctx), // 租户同理
		SnapshotID: u.latestSnapshotID(ctx, def.ID),
	}
	if err := u.repo.CreateTask(ctx, t); err != nil {
		return "", err
	}
	return u.executeTaskNow(ctx, t, def)
}

// executeTaskNow 同步执行任务（worker 主路径与子 Agent 委派共用）：
// 认领 → 建立执行上下文 → 执行图 → 按结果收尾。返回最终答案。
func (u *UseCase) executeTaskNow(ctx context.Context, t *Task, def *AgentDef) (string, error) {
	// ① Redlock 分布式锁：同一任务跨节点/跨 worker 互斥（队列重复投递、
	// 恢复扫描与实时提交并发等场景的最后一道防线）
	release, err := u.acquireTaskLock(ctx, t.ID)
	if err != nil {
		return "", err
	}
	defer release()

	// ② 原子认领：pending → running（并发安全），同时写入执行租约。
	if err := u.claimPendingTask(ctx, t); err != nil {
		return "", err
	}

	// 按任务钉住的快照加载配置（任务提交后定义再改也不影响这一条的执行内容）
	def, snap := u.defForTask(ctx, t, def)

	// 执行链路根 span：一次执行一条 Trace，LLM / MCP / RAG / Skill 的 span 都挂在它下面。
	ctx, taskSpan := u.startTaskTrace(ctx, t, def, snap)
	var runErr error
	// 用 EndPtr 而不是 End：defer 求值那一刻才知道最终错误
	defer taskSpan.EndPtr(&runErr)

	rec := u.newTaskRecorder(t, def, snap)

	runCtx, handle := u.taskRunContext(ctx, t)
	defer handle.release()
	stopLease := u.startLeaseRenewal(runCtx, t.ID, handle.cancel)
	defer stopLease()

	runRes, runErr := u.runAuthorizedTask(runCtx, ctx, t, def, rec)
	answer := ""
	if runRes != nil {
		answer = runRes.Answer
	}
	answer, runErr = u.settleBudget(runCtx, rec, runRes, runErr, answer)

	now := time.Now()
	t.FinishedAt = now
	if runErr != nil {
		return "", u.finishTaskError(ctx, runCtx, t, rec, runErr, now)
	}
	u.finishTaskSuccess(t, rec, answer)
	return answer, nil
}

// claimPendingTask 原子认领任务并置于 running：pending → running 走 CAS，
// 同时写入执行租约（进程被 OOM kill / 被驱逐时由清扫协程按租约收回重排）。
func (u *UseCase) claimPendingTask(ctx context.Context, t *Task) error {
	if t.Status == TaskPending {
		lease := u.leaseFor(t, time.Now())
		ok, err := u.repo.ClaimTask(ctx, t.ID, lease)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: 已被其他 worker 认领", ErrTaskStateDeny)
		}
		t.Attempt = lease.Attempt
		t.LeaseOwner = lease.Owner
		t.LeaseExpiresAt = lease.ExpiresAt
		t.DeadlineAt = lease.Deadline
		t.NextAttemptAt = time.Time{}
	}
	t.Status = TaskRunning
	if t.StartedAt.IsZero() {
		t.StartedAt = time.Now() // checkpoint 续跑时保留原始开始时间，耗时统计不被重置
	}
	if t.Progress < 5 {
		t.Progress = 5
	}
	_ = u.repo.SaveTask(ctx, t)
	return nil
}

// startTaskTrace 开任务根 span，并把 trace id 落到任务行
// （内存 trace 被淘汰后，仍可拿它去 collector 查历史链路）。
func (u *UseCase) startTaskTrace(ctx context.Context, t *Task, def *AgentDef, snap *Snapshot) (context.Context, *trace.SpanHandle) {
	ctx, span := trace.Start(ctx, "task.run",
		trace.String(trace.AttrKind, trace.KindTask),
		trace.String(trace.AttrTaskID, strconv.FormatUint(t.ID, 10)),
		trace.String(trace.AttrAgentKey, def.AgentKey),
		trace.Int(trace.AttrAttempt, t.Attempt),
		trace.Int(trace.AttrDepth, t.Depth),
		trace.String(trace.AttrTenantID, t.TenantID),
	)
	t.TraceID = span.TraceID()
	if t.TraceID != "" {
		_ = u.repo.SaveTask(ctx, t)
	}
	if snap != nil {
		span.Set(trace.AttrSnapshotID, snap.ID)
	}
	return ctx, span
}

// newTaskRecorder 建立任务事件记录器并写入初始事件（状态、首份快照、快照绑定信息）。
func (u *UseCase) newTaskRecorder(t *Task, def *AgentDef, snap *Snapshot) *Recorder {
	rec := &Recorder{u: u, task: t, def: def, mu: &sync.Mutex{}}
	rec.status("", TaskRunning)
	rec.snapshot()
	if snap != nil {
		rec.event(EventSnapshot, 0, map[string]any{
			"snapshot_id": snap.ID,
			"version":     snap.Version,
			"checksum":    snap.Checksum,
		})
	}
	return rec
}

// runHandle 任务运行句柄：取消执行并释放本次运行占用的上下文资源。
type runHandle struct {
	cancel  context.CancelFunc
	release func()
}

// taskRunContext 派生任务执行 ctx：套上任务截止时间、注册取消句柄，
// 并把任务归属身份下传给后台执行链路。
//
// 截止时间到期强制收敛为 timeout：不这么做就只能等外部掐断连接，
// 结果会被记成「用户取消」，超时率与取消率混在一起无法区分。
func (u *UseCase) taskRunContext(ctx context.Context, t *Task) (context.Context, runHandle) {
	parent := ctx
	stopDeadline := func() {}
	if !t.DeadlineAt.IsZero() {
		if left := time.Until(t.DeadlineAt); left > 0 {
			parent, stopDeadline = context.WithTimeout(ctx, left)
		}
	}
	runCtx, cancel := context.WithCancel(parent)
	// 身份下传：任务执行（worker / 委派）的 ctx 来自后台 worker，没有请求身份；
	// 注入任务归属身份后，任务内的媒体生成 / LLM 调用记录才能落到归属用户名下
	// （媒体历史、成本账单按用户可查）。
	if identity.UserID(runCtx) == "" && t.UserID != "" && t.UserID != identity.DefaultUser {
		runCtx = identity.With(runCtx, identity.Info{UserID: t.UserID, TenantID: t.TenantID, Auth: "task"})
	}
	u.registerCancel(t.ID, cancel)
	release := func() {
		cancel()
		stopDeadline()
		u.unregisterCancel(t.ID)
	}
	return runCtx, runHandle{cancel: cancel, release: release}
}

// runAuthorizedTask 运行时二次授权后执行图。
// 快照冻结的是配置，不是权限：任务恢复 / 重试期间归属或授权可能已变，
// 执行前重新问一次「这个主体还能不能跑这个 Agent」。
func (u *UseCase) runAuthorizedTask(runCtx, reqCtx context.Context, t *Task, def *AgentDef, rec *Recorder) (*RunResult, error) {
	if err := u.authorizeTaskRuntime(reqCtx, t, def); err != nil {
		return nil, err
	}
	return u.runGraph(runCtx, def, t.Input, rec)
}

// settleBudget 预算耗尽不是系统故障：统一按「成功但未跑完」处理，
// 并把用量写进事件流，前端任务详情能直接看到 budget_exceeded 与实际消耗。
func (u *UseCase) settleBudget(runCtx context.Context, rec *Recorder, runRes *RunResult, runErr error, answer string) (string, error) {
	switch {
	case errors.Is(runErr, budget.ErrExceeded):
		if strings.TrimSpace(answer) == "" {
			answer = "已用尽本轮执行预算（budget.maxTokens / maxCalls），任务未产出结论。可提高配额后重跑。"
		}
		rec.event(EventError, rec.turn, map[string]any{
			"message":         "token 预算耗尽，任务提前收敛",
			"budget_exceeded": true,
			"budget":          budget.From(runCtx).Snapshot(),
		})
		return answer, nil
	case runRes != nil && runRes.BudgetExceeded:
		rec.event(EventThought, rec.turn, map[string]any{
			"budget_exceeded": true,
			"budget":          budget.From(runCtx).Snapshot(),
		})
	}
	return answer, runErr
}

// finishTaskError 失败收尾：区分「等审批挂起 / 停机中断 / 退避重试 / 终态失败」，
// 返回原错误供调用方上抛。
func (u *UseCase) finishTaskError(reqCtx, runCtx context.Context, t *Task, rec *Recorder, runErr error, now time.Time) error {
	// 超时判定以任务自身的截止时间为准，不看 ctx：sync 调用方的 ctx 也可能有
	// 截止时间，那是「调用方失去耐心」，不该算成任务超时。
	timedOut := !t.DeadlineAt.IsZero() && !now.Before(t.DeadlineAt)

	// 人工审批闸门（O3）：命中 require_approval / 高危转人工 → 任务挂起。
	// 不写终态、不归档：任务留在任务池，批准后置回 pending 从 checkpoint 续跑。
	if errors.Is(runErr, ErrApprovalNeeded) {
		u.pauseTaskForApproval(t, rec, now)
		return runErr
	}
	// 停机导致的中断：不写终态。任务保持 running，下次启动由
	// recoverInterrupted 收回重排，避免被误标成「已取消」而丢失。
	// 租约保留：新进程启动时靠它（或直接扫 running）识别遗留任务。
	if u.draining.Load() && errors.Is(runErr, context.Canceled) {
		rec.event(EventError, rec.turn, map[string]any{"message": "服务停止，任务中断，将在重启后自动重跑"})
		rec.status(TaskRunning, TaskRunning)
		t.ErrorMsg = "服务停止，任务中断，将在重启后自动重跑"
		t.FinishedAt = time.Time{}
		_ = u.repo.SaveTask(u.baseCtx, t)
		rec.snapshot()
		return runErr
	}
	// 业务失败且调用方显式要求重试（max_attempts>1）：进 retry_wait，
	// 退避到期后由清扫协程置回 pending 重新入队。
	// 默认 max_attempts=0 不走这条路——大模型任务的失败多是确定性的，
	// 无脑重试只会把 token 烧在同一个坑里。
	if !timedOut && u.shouldRetryBusiness(t) && retryableBusinessError(runErr) {
		u.scheduleTaskRetry(t, rec, runErr, now)
		return runErr
	}

	switch {
	case timedOut:
		t.Status = TaskTimeout
		t.ErrorMsg = "任务执行超时（超过 " + u.opt.TaskTimeout.String() + "）"
	case errors.Is(runCtx.Err(), context.Canceled) || errors.Is(reqCtx.Err(), context.Canceled) || errors.Is(reqCtx.Err(), context.DeadlineExceeded):
		t.Status = TaskCanceled
		t.ErrorMsg = "任务被取消"
	default:
		t.Status = TaskFailed
		t.ErrorMsg = runErr.Error()
	}
	t.FinishedAt = now
	t.LeaseOwner, t.LeaseExpiresAt = "", time.Time{}
	rec.event(EventError, rec.turn, map[string]any{"message": t.ErrorMsg})
	rec.status(TaskRunning, t.Status)
	t.Progress = 100
	// running → 终态走 CAS：审批驳回 / 挂起期取消可能先一步落了终态，
	// 后到的 worker 只补事件、不覆盖别人的结论
	if ok, terr := u.repo.TransitionTask(u.baseCtx, t.ID, []string{TaskRunning}, t); terr != nil || !ok {
		if terr != nil {
			u.warn("任务终态落库失败", "task", t.ID, "err", terr)
		}
	}
	u.repo.TrimCheckpoints(u.baseCtx, t.ID, 5)
	rec.snapshot()
	return runErr
}

// pauseTaskForApproval 把任务挂起等待人工审批（running → paused 走 CAS：
// 期间若已被取消，就不要再把状态改回 paused）。
func (u *UseCase) pauseTaskForApproval(t *Task, rec *Recorder, now time.Time) {
	t.Status = TaskPaused
	t.ErrorMsg = "等待人工审批"
	t.FinishedAt = time.Time{}
	t.LeaseOwner, t.LeaseExpiresAt = "", time.Time{}
	rec.status(TaskRunning, TaskPaused)
	if ok, perr := u.repo.TransitionTask(u.baseCtx, t.ID, []string{TaskRunning}, t); perr == nil && !ok {
		rec.event(EventError, rec.turn, map[string]any{"message": "任务状态已被并发修改，放弃挂起"})
	}
	rec.snapshot()
}

// scheduleTaskRetry 把可重试的业务失败置入 retry_wait，保留 checkpoint
// （重排后从断点续跑，不重头再来）。
func (u *UseCase) scheduleTaskRetry(t *Task, rec *Recorder, runErr error, now time.Time) {
	t.Status = TaskRetryWait
	t.ErrorMsg = runErr.Error()
	t.Progress = 0
	t.FinishedAt = time.Time{}
	t.LeaseOwner, t.LeaseExpiresAt = "", time.Time{}
	t.NextAttemptAt = now.Add(RetryBackoff(t.Attempt))
	rec.event(EventError, rec.turn, map[string]any{
		"message":          "第 " + strconv.Itoa(t.Attempt) + " 次尝试失败，等待重试",
		"retry_wait_until": t.NextAttemptAt.Format(time.RFC3339),
		"attempt":          t.Attempt,
	})
	rec.status(TaskRunning, TaskRetryWait)
	if ok, terr := u.repo.TransitionTask(u.baseCtx, t.ID, []string{TaskRunning}, t); terr != nil || !ok {
		if terr != nil {
			u.warn("任务重试等待落库失败", "task", t.ID, "err", terr)
		}
	}
	rec.snapshot()
}

// finishTaskSuccess 成功收尾：running → succeeded 走 CAS（只有当前仍是 running
// 才允许落成功终态），并清理过期 checkpoint。
func (u *UseCase) finishTaskSuccess(t *Task, rec *Recorder, answer string) {
	t.Status = TaskSucceeded
	t.Result = answer
	t.Progress = 100
	t.LeaseOwner, t.LeaseExpiresAt = "", time.Time{}
	rec.status(TaskRunning, TaskSucceeded)
	if ok, terr := u.repo.TransitionTask(u.baseCtx, t.ID, []string{TaskRunning}, t); terr != nil || !ok {
		if terr != nil {
			u.warn("任务终态落库失败", "task", t.ID, "err", terr)
		}
	}
	u.repo.TrimCheckpoints(u.baseCtx, t.ID, 5)
	rec.snapshot()
}

// registerCancel 登记运行中任务的取消句柄（供取消接口 / 审批恢复使用）。
func (u *UseCase) registerCancel(id uint64, cancel context.CancelFunc) {
	u.runMu.Lock()
	u.cancels[id] = cancel
	u.runMu.Unlock()
}

// unregisterCancel 移除任务取消句柄。
func (u *UseCase) unregisterCancel(id uint64) {
	u.runMu.Lock()
	delete(u.cancels, id)
	u.runMu.Unlock()
}

// cancelRunning 调用任务当前的取消句柄（不存在时静默返回）。
func (u *UseCase) cancelRunning(id uint64) {
	u.runMu.Lock()
	cancel, ok := u.cancels[id]
	u.runMu.Unlock()
	if ok {
		cancel()
	}
}
