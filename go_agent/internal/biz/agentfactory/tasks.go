package agentfactory

import (
	"context"
	"fmt"
	"go_agent/internal/pkg/identity"
	"time"
)

// SubmitTask 提交异步任务：落库 pending → Redis 入队
func (u *UseCase) SubmitTask(ctx context.Context, in TaskInput) (*Task, error) {
	if u.draining.Load() {
		return nil, ErrShuttingDown
	}
	if err := in.Normalize(); err != nil {
		return nil, err
	}
	var def *AgentDef
	var err error
	if in.AgentDefID > 0 {
		def, err = u.GetDef(ctx, in.AgentDefID)
	} else {
		def, err = u.loadDefByKey(ctx, in.AgentKey)
	}
	if err != nil {
		return nil, err
	}
	if !def.Enabled {
		return nil, fmt.Errorf("%w: Agent「%s」已停用，先启用再提交", ErrInvalidTask, def.Name)
	}
	task := &Task{
		AgentDefID: def.ID,
		AgentKey:   def.AgentKey,
		Title:      truncateRunes(in.Input, 80),
		Input:      in.Input,
		Status:     TaskPending,
		ConvID:     in.ConvID,
		// 归属用户取自提交时的请求身份：worker 后续用 baseCtx 执行，但归属不再变化。
		// 委派出的子任务在同一 ctx 下提交，因此天然继承父任务身份。
		// cron 自动排期走 baseCtx（无请求身份）→ 落在 default 作用域。
		UserID:   identity.UserID(ctx),
		TenantID: identity.TenantID(ctx),
		// 业务重试次数由调用方决定：默认 0（一次失败即终态），
		// 基础设施故障的重试上限由 Options.MaxAttempts 兜底
		MaxAttempts: in.MaxAttempts,
		// 钉住提交时刻的配置快照：之后改提示词 / 能力不影响这条任务
		SnapshotID: u.latestSnapshotID(ctx, def.ID),
	}
	if err := u.repo.CreateTask(ctx, task); err != nil {
		return nil, err
	}
	if err := u.cache.EnqueueTask(ctx, task.ID); err != nil {
		// 入队失败不静默：直接报错，任务留在 pending，恢复扫描会重新入队
		return task, fmt.Errorf("任务已保存但入队失败（worker 稍后会自动拾起）: %w", err)
	}
	return task, nil
}

// ListTasks 任务列表
func (u *UseCase) ListTasks(ctx context.Context, f TaskFilter) ([]Task, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	return u.repo.ListTasks(ctx, f)
}

// GetTask 任务详情（运行中优先读 Redis 快照，实时性更好）
func (u *UseCase) GetTask(ctx context.Context, id uint64) (*Task, error) {
	if t, ok := u.cache.GetTask(ctx, id); ok {
		return t, nil
	}
	t, err := u.repo.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// TaskEvents 任务事件（trace 链路）
func (u *UseCase) TaskEvents(ctx context.Context, taskID uint64, limit int) ([]TaskEvent, error) {
	if _, err := u.repo.GetTask(ctx, taskID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	return u.repo.ListEvents(ctx, taskID, limit)
}

// CancelTask 取消任务：pending 直接置 canceled；running 通过 ctx 取消执行
//
// 状态判断与写库之间必须没有窗口（P1-05）：取消「读到的 pending」时，worker 可能
// 已经认领成 running 并开始产生副作用，此时再把 running 覆盖成 canceled，
// 库里就成了「已取消」，而事实是「已经执行过」。所以这里用 CAS：
// 迁移失败说明状态变了，重新读一次按新状态处理。
func (u *UseCase) CancelTask(ctx context.Context, id uint64) (*Task, error) {
	for attempt := 0; attempt < 3; attempt++ {
		t, err := u.repo.GetTask(ctx, id)
		if err != nil {
			return nil, err
		}
		switch t.Status {
		case TaskPending, TaskPaused, TaskRetryWait:
			prev := t.Status
			t.Status = TaskCanceled
			t.FinishedAt = time.Now()
			t.LeaseOwner, t.LeaseExpiresAt, t.NextAttemptAt = "", time.Time{}, time.Time{}
			switch prev {
			case TaskPaused:
				// 挂起任务取消 = 直接驳回终态（清 checkpoint，不再等审批）
				t.ErrorMsg = "任务在审批挂起期间被取消"
			case TaskRetryWait:
				// 重试等待中的任务没有执行体在跑，直接终态，不必等退避到期
				t.ErrorMsg = "任务在重试等待期间被取消"
			}
			ok, err := u.repo.TransitionTask(ctx, id, []string{prev}, t)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue // 状态被 worker / 审批改掉了，重新读一次
			}
			if prev == TaskPaused {
				u.repo.TrimCheckpoints(ctx, id, 0)
				u.emitSystemEvent(ctx, id, EventApproval, map[string]any{"decision": "cancel", "by": identity.UserID(ctx)})
			}
			return t, nil
		case TaskRunning:
			u.cancelRunning(id)
			return t, nil
		case TaskSucceeded, TaskFailed, TaskCanceled, TaskTimeout:
			return nil, fmt.Errorf("%w: 任务已是终态 %s", ErrTaskStateDeny, t.Status)
		default:
			return nil, ErrTaskStateDeny
		}
	}
	return nil, fmt.Errorf("%w: 任务状态反复变化，请稍后重试", ErrTaskStateDeny)
}

// RetryTask 重试终态任务：终态任务已归档在任务历史表，先复活回任务池
// （重置为 pending），再重新入队（trace 保留在同一条任务上）
func (u *UseCase) RetryTask(ctx context.Context, id uint64) (*Task, error) {
	t, err := u.repo.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if !IsTerminalStatus(t.Status) {
		return nil, fmt.Errorf("%w: 仅终态任务可重试，当前 %s", ErrTaskStateDeny, t.Status)
	}
	// 重试 = 完整重跑：清掉旧 checkpoint（审批续跑走 ApproveTask，两条路径不混用）
	u.repo.TrimCheckpoints(ctx, id, 0)
	t.Status = TaskPending
	t.Progress = 0
	t.Result = ""
	t.ErrorMsg = ""
	t.FinishedAt = time.Time{}
	t.Archived = false
	// 手工重试是「人确认后再来一次」：预算重新给满，别让上次的死信原因与
	// attempt 计数影响这次判定（否则第一次失联就直接又进死信）
	t.Attempt = 0
	t.DeadLetterReason = ""
	t.LeaseOwner, t.LeaseExpiresAt = "", time.Time{}
	t.NextAttemptAt, t.DeadlineAt = time.Time{}, time.Time{}
	// 历史表 → 任务池（事务内完成插池 + 删历史）
	if err := u.repo.ReviveTask(ctx, t); err != nil {
		return nil, err
	}
	if err := u.cache.EnqueueTask(ctx, t.ID); err != nil {
		return t, fmt.Errorf("重新入队失败（恢复扫描会自动拾起）: %w", err)
	}
	return t, nil
}

// Stats 规模统计
func (u *UseCase) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	defs, err := u.repo.ListDefs(ctx, DefFilter{Limit: 10000})
	if err != nil {
		return st, err
	}
	st.Agents = int64(len(defs))
	for _, d := range defs {
		if d.Enabled {
			st.EnabledAgents++
		}
		if d.Source == SourceLLM {
			st.LLMBorn++
		}
		if d.Sandbox {
			st.Sandboxed++
		}
		if d.Vectorized {
			st.Vectorized++
		}
	}
	taskCounts, err := u.repo.CountTasksByStatus(ctx)
	if err != nil {
		return st, err
	}
	for status, n := range taskCounts {
		st.Tasks += n
		switch status {
		case TaskPending:
			st.Pending = n
		case TaskRunning:
			st.Running = n
		case TaskRetryWait:
			st.RetryWait = n
		case TaskSucceeded:
			st.Succeeded = n
		case TaskFailed:
			st.Failed = n
		case TaskCanceled:
			st.Canceled = n
		case TaskTimeout:
			st.Timeout = n
		}
	}
	if caps, err := u.catalog.Schemas(ctx); err == nil {
		st.Capabilities = int64(len(caps))
	}
	return st, nil
}
