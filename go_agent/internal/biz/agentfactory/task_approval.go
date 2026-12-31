package agentfactory

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go_agent/internal/biz/audit"
	"go_agent/internal/pkg/identity"
)

// ApproveTask 审批挂起中的任务（O3）：approve 为「这一次具体调用」签发凭据
// （能力 + 参数指纹 + 策略版本）并置回 pending 从 checkpoint 续跑；reject 直接终态失败。
func (u *UseCase) ApproveTask(ctx context.Context, id uint64, decision, note string) (*Task, error) {
	t, err := u.repo.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if t.Status != TaskPaused {
		return nil, fmt.Errorf("%w: 仅挂起（paused）任务可审批，当前 %s", ErrTaskStateDeny, t.Status)
	}
	decision = strings.ToLower(strings.TrimSpace(decision))
	switch decision {
	case "approve":
		return u.approvePausedTask(ctx, t, note)
	case "reject":
		return u.rejectPausedTask(ctx, t, note)
	default:
		return nil, fmt.Errorf("%w: decision 仅支持 approve / reject", ErrInvalidTask)
	}
}

// rejectPausedTask 驳回：直接落终态 failed 并清理 checkpoint。
func (u *UseCase) rejectPausedTask(ctx context.Context, t *Task, note string) (*Task, error) {
	payload := map[string]any{
		"decision": "reject",
		"by":       identity.UserID(ctx),
		"note":     truncateRunes(note, 500),
	}
	t.Status = TaskFailed
	t.ErrorMsg = "人工驳回：" + truncateRunes(note, 300)
	t.FinishedAt = time.Now()
	// paused → failed 走 CAS：审批与「挂起期取消」可能同时发生，
	// 后到的那个不能把对方的结果覆盖掉
	ok, err := u.repo.TransitionTask(ctx, t.ID, []string{TaskPaused}, t)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: 任务状态已变化（可能已被取消），请刷新后重试", ErrTaskStateDeny)
	}
	u.repo.TrimCheckpoints(ctx, t.ID, 0)
	u.emitSystemEvent(ctx, t.ID, EventApproval, payload)
	return t, nil
}

// approvePausedTask 批准：签发一次性凭据后把任务置回 pending 重新入队，
// 从 checkpoint 续跑（续跑时同一调用命中已签发凭据，不再重复挂起）。
func (u *UseCase) approvePausedTask(ctx context.Context, t *Task, note string) (*Task, error) {
	id := t.ID
	by := identity.UserID(ctx)
	payload := map[string]any{"decision": "approve", "by": by, "note": truncateRunes(note, 500)}

	cp, _ := u.repo.LatestCheckpoint(ctx, id)
	var st *RunState
	if cp != nil {
		st = decodeState(cp.State)
	}
	if st == nil {
		st = newState(t.Input)
	}
	req, hasReq := approvalRequest{}, false
	if cp != nil {
		req, hasReq = decodeApprovalCursor(cp.Cursor)
	}
	if hasReq {
		if err := u.grantApproval(ctx, t, st, req, note, by, payload); err != nil {
			return nil, err
		}
	} else {
		// 老格式 / 损坏的挂起点：不补发凭据。续跑时会重新命中闸门并生成新的
		// 挂起点——多问一次人，好过按能力名补一张永久通行证。
		audit.Info(ctx, "agentfactory.task.approve", "task", fmt.Sprint(id), map[string]any{
			"approver": by, "note": "无可解析的审批挂起点，续跑将重新申请",
		})
	}
	if cp != nil {
		st.Cursor = ""
		_ = u.repo.SaveCheckpoint(ctx, &TaskCheckpoint{
			TaskID:    id,
			Seq:       cp.Seq + 1,
			GraphType: cp.GraphType,
			Cursor:    `{"kind":"resume"}`,
			State:     encodeState(st),
			CreatedAt: time.Now(),
		})
	}
	t.Status = TaskPending
	t.ErrorMsg = ""
	// 理论上 paused 任务没有运行句柄，防御性清理
	u.cancelRunning(id)
	// paused → pending 走 CAS：期间可能被取消（另一个请求已经落了 canceled）
	ok, err := u.repo.TransitionTask(ctx, id, []string{TaskPaused}, t)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: 任务状态已变化（可能已被取消），请刷新后重试", ErrTaskStateDeny)
	}
	if err := u.cache.EnqueueTask(ctx, t.ID); err != nil {
		return t, fmt.Errorf("重新入队失败（恢复扫描会自动拾起）: %w", err)
	}
	u.emitSystemEvent(ctx, id, EventApproval, payload)
	return t, nil
}

// grantApproval 校验审批人资格，并为这一次具体调用签发凭据写入运行状态。
func (u *UseCase) grantApproval(ctx context.Context, t *Task, st *RunState, req approvalRequest, note, by string, payload map[string]any) error {
	// 审批人资格：请求人自批高危一律拒绝；跨用户审批需要管理员
	selfApproved, err := u.checkApprover(ctx, t, req)
	if err != nil {
		return err
	}
	now := time.Now()
	grant := ApprovalGrant{
		Ability:       req.Ability,
		ArgsHash:      req.ArgsHash,
		PolicyVersion: req.PolicyVersion,
		Requester:     t.UserID,
		Approver:      by,
		Decision:      "approve",
		Reason:        truncateRunes(note, 500),
		HighRisk:      req.HighRisk,
		CreatedAt:     now,
		ExpiresAt:     now.Add(defaultApprovalTTL),
		SelfApproved:  selfApproved,
	}
	st.grant(grant)
	payload["ability"] = req.Ability
	payload["args_hash"] = req.ArgsHash
	payload["requester"] = t.UserID
	payload["policy_version"] = req.PolicyVersion
	payload["expires_at"] = grant.ExpiresAt.Format(time.RFC3339)
	payload["high_risk"] = req.HighRisk
	if len(req.Approvers) > 0 {
		payload["approvers"] = req.Approvers
	}
	if selfApproved {
		payload["self_approved"] = true
	}
	audit.Info(ctx, "agentfactory.task.approve", "task", fmt.Sprint(t.ID), map[string]any{
		"ability": req.Ability, "args_hash": req.ArgsHash, "requester": t.UserID,
		"approver": by, "high_risk": req.HighRisk, "self_approved": selfApproved,
		"policy_version": req.PolicyVersion,
	})
	return nil
}

// emitSystemEvent 无 Recorder 场景下直接落一条任务事件（审批结论等系统事件）
func (u *UseCase) emitSystemEvent(ctx context.Context, taskID uint64, typ string, payload any) {
	_ = u.repo.AddEvent(u.baseCtx, &TaskEvent{
		TaskID:    taskID,
		Type:      typ,
		Payload:   marshalPayload(payload),
		CreatedAt: time.Now(),
	})
}

// approvalTimeoutScan 审批超时扫描（随调度器每 30s 跑一次）：挂起超过
// Agent 配置的超时（默认 72h）自动驳回，避免任务永久悬挂。
func (u *UseCase) approvalTimeoutScan(ctx context.Context) {
	tasks, err := u.repo.ListTasks(ctx, TaskFilter{Status: TaskPaused, Limit: 200})
	if err != nil {
		u.warn("审批超时扫描失败", "err", err)
		return
	}
	for i := range tasks {
		t := &tasks[i]
		cp, err := u.repo.LatestCheckpoint(ctx, t.ID)
		if err != nil || cp == nil {
			continue
		}
		timeout := 72 * time.Hour
		if def, derr := u.repo.GetDef(ctx, t.AgentDefID); derr == nil && def != nil && def.ApprovalTimeoutHours > 0 {
			timeout = time.Duration(def.ApprovalTimeoutHours) * time.Hour
		}
		if time.Since(cp.CreatedAt) <= timeout {
			continue
		}
		t.Status = TaskFailed
		t.ErrorMsg = "审批超时自动驳回"
		t.FinishedAt = time.Now()
		// paused → failed 走 CAS：扫描与「人工审批/取消」可能同时发生，
		// 输掉的一方不能把对方已落库的结论覆盖成「审批超时」
		ok, terr := u.repo.TransitionTask(ctx, t.ID, []string{TaskPaused}, t)
		if terr != nil || !ok {
			if terr != nil {
				u.warn("审批超时落库失败", "task", t.ID, "err", terr)
			}
			continue
		}
		u.repo.TrimCheckpoints(ctx, t.ID, 0)
		u.emitSystemEvent(ctx, t.ID, EventApproval, map[string]any{
			"decision": "reject", "by": "system", "note": "审批超时自动驳回",
		})
	}
}
