package agentfactory

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// runChildTask 委派子 Agent：建子任务 → 内联执行 → 记链路。
// 返回子任务与最终答案（多 Agent 协作的链路树在此形成）。
func (u *UseCase) runChildTask(ctx context.Context, parent *Task, agentKey, input string, rec *Recorder) (*Task, string, error) {
	def, err := u.loadDefByKey(ctx, agentKey)
	if err != nil {
		return nil, "", fmt.Errorf("委派目标 %q 不存在或已停用: %w", agentKey, err)
	}
	if !def.Enabled {
		return nil, "", fmt.Errorf("委派目标 %q 已停用", agentKey)
	}

	child := &Task{
		AgentDefID:   def.ID,
		AgentKey:     def.AgentKey,
		Title:        truncateRunes(input, 80),
		Input:        input,
		Status:       TaskPending,
		ParentTaskID: parent.ID,
		Depth:        parent.Depth + 1,
	}
	// 委派上下文：能力交集（父 ∩ 子）、深度闸门、归属继承。
	// 不这么做，委派就成了绕过父 Agent 能力边界的后门。
	if err := u.ApplyDelegation(parent, child, def); err != nil {
		return nil, "", err
	}
	child.SnapshotID = u.latestSnapshotID(ctx, def.ID)
	if err := u.repo.CreateTask(ctx, child); err != nil {
		return nil, "", fmt.Errorf("创建子任务失败: %w", err)
	}
	rec.event(EventDelegate, rec.turn, map[string]any{"agent": agentKey, "child_task_id": child.ID, "input": truncateRunes(input, 500)})

	answer, err := u.executeTaskNow(ctx, child, def)
	if err != nil {
		// 子任务挂起等审批：不能折成「普通失败」往上抛——父任务会把它当成
		// 一次失败继续推理，等于用别的路径把被审批挡住的事做掉。
		if errors.Is(err, ErrApprovalNeeded) {
			return child, "", childApprovalError(child, agentKey)
		}
		return child, "", err
	}
	return child, answer, nil
}

// convergeAnswer 预算耗尽时的收敛答案：取最近一条中间结论作为部分结果。
// 优先用 digest（早期轮次的一句话摘要），没有再退到 recent（最近轮次全文）。
func convergeAnswer(digest, recent []string) string {
	tail := ""
	for i := len(digest) - 1; i >= 0; i-- {
		if v := strings.TrimSpace(digest[i]); v != "" {
			tail = v
			break
		}
	}
	if tail == "" {
		for i := len(recent) - 1; i >= 0; i-- {
			if v := strings.TrimSpace(recent[i]); v != "" {
				tail = v
				break
			}
		}
	}
	head := "已用尽本轮执行预算（budget.maxTokens / maxCalls），以下是目前收集到的中间结论；" +
		"任务未全部完成，可提高配额后重跑。"
	if tail == "" {
		return head + "\n（暂无可用的中间结论）"
	}
	return head + "\n\n" + truncateRunes(tail, 1200)
}

// parallelLimit 并行波次上限：未配置时用 defaultMaxParallel。
func (u *UseCase) parallelLimit() int {
	if u.opt.MaxParallel > 0 {
		return u.opt.MaxParallel
	}
	return defaultMaxParallel
}
