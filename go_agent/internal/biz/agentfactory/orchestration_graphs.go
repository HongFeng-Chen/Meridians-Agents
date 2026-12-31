package agentfactory

import (
	"context"
	"fmt"
	"strings"
)

func (u *UseCase) runOrchestrator(ctx context.Context, def *AgentDef, input string, rec *Recorder, hierarchical bool, st *RunState) (*RunResult, error) {
	members := u.memberKeys(def)
	mode := "协调器（orchestrator）"
	extra := "为每个步骤指定负责成员：agent 字段填成员标识，让不同专长的成员分头执行。"
	if hierarchical {
		mode = "分层（hierarchical）"
		extra = "先把目标拆成 2~4 个子目标，每个子目标指定一个负责成员；成员会自己再细化执行。"
	}
	if len(members) == 0 {
		return nil, fmt.Errorf("%w: %s 模式需要至少一个编排成员（在画布上连入成员 Agent）", ErrInvalidDef, mode)
	}

	if st == nil {
		st = newState(input)
	}
	rec.st = st
	if len(st.Steps) == 0 {
		steps, err := u.makePlan(ctx, def, input, extra, rec)
		if err != nil {
			return nil, fmt.Errorf("生成计划失败: %w", err)
		}
		if len(steps) == 0 {
			return u.runSimple(ctx, def, input, rec)
		}
		st.Steps = steps
		rec.event(EventPlan, rec.turn, map[string]any{"steps": steps, "mode": def.GraphType})
	}

	system, err := u.buildSystemPrompt(ctx, def, effectiveCapabilities(rec.task, def))
	if err != nil {
		return nil, err
	}
	for i := st.StepIdx; i < len(st.Steps); i++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("执行被取消: %w", err)
		}
		s := st.Steps[i]
		// 未指定成员或成员不合法：按顺序轮转分配，保证每个成员都被用上
		if s.Agent == "" || !containsStr(members, s.Agent) {
			s.Agent = members[i%len(members)]
			st.Steps[i].Agent = s.Agent
		}
		goal := s.Goal
		if hierarchical {
			goal = "你是该子目标的负责人，请先把子目标细化为 2~4 个子步骤，再逐个执行并给出结果。\n子目标：" + s.Goal
		}
		rec.setProgress(10 + i*75/len(st.Steps))
		rec.event(EventNode, rec.turn, map[string]any{
			"node": fmt.Sprintf("subgoal-%d", i+1), "kind": "subgoal", "agent": s.Agent,
			"status": "running", "output": truncateRunes(s.Goal, 300),
		})
		got, serr := u.execPlanStep(ctx, def, rec, system, input, st.Done, planStep{Goal: goal, Agent: s.Agent}, nil)
		if serr != nil {
			// 单个成员失败不整体失败，如实记入汇总材料
			rec.event(EventNode, rec.turn, map[string]any{
				"node": fmt.Sprintf("subgoal-%d", i+1), "kind": "subgoal", "agent": s.Agent,
				"status": "failed", "output": truncateRunes(serr.Error(), 500),
			})
			got = fmt.Sprintf("[执行失败] %v", serr)
		} else {
			rec.event(EventNode, rec.turn, map[string]any{
				"node": fmt.Sprintf("subgoal-%d", i+1), "kind": "subgoal", "agent": s.Agent,
				"status": "done", "output": truncateRunes(got, 800),
			})
		}
		st.Done = append(st.Done, fmt.Sprintf("子目标 %d（%s，由 %s 负责）：%s", i+1, s.Goal, s.Agent, got))
		st.StepIdx = i + 1
		rec.checkpoint(fmt.Sprintf(`{"kind":"plan_step","index":%d}`, st.StepIdx))
	}

	rec.setProgress(92)
	answer, err := u.synthesizePlan(ctx, def, input, st.Done)
	if err != nil {
		return nil, err
	}
	rec.turn++
	return u.finish(rec, answer), nil
}

func (u *UseCase) runDebate(ctx context.Context, def *AgentDef, input string, rec *Recorder, st *RunState) (*RunResult, error) {
	members := u.memberKeys(def)
	if len(members) < 2 {
		return nil, fmt.Errorf("%w: 辩论（debate）模式需要至少 2 个成员（正方 / 反方）", ErrInvalidDef)
	}
	pro, con := members[0], members[1]
	rounds := clampInt(u.turnBudget(def, 2), 1, 4)

	if st == nil {
		st = newState(input)
	}
	rec.st = st

	// 正方首轮（续跑时复用 checkpoint 里的方案）
	rec.setProgress(10)
	if st.Proposal == "" {
		proposal, err := u.delegate(ctx, rec, pro,
			fmt.Sprintf("## 任务\n%s\n\n## 你的角色\n你是正方。请给出一个完整、可执行的方案，并说明关键理由与依据。", input))
		if err != nil {
			return nil, fmt.Errorf("正方首轮发言失败: %w", err)
		}
		st.Proposal = proposal
		rec.event(EventNode, rec.turn, map[string]any{"node": "proposal", "kind": "debate", "agent": pro, "status": "done", "output": truncateRunes(proposal, 800)})
		rec.checkpoint(`{"kind":"round","round":0}`)
	}

	for r := st.Round + 1; r <= rounds; r++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("执行被取消: %w", err)
		}
		rec.setProgress(20 + r*50/rounds)
		critique, cerr := u.delegate(ctx, rec, con,
			fmt.Sprintf("## 任务\n%s\n\n## 正方方案\n%s\n\n## 你的角色\n你是反方。请挑出其中事实错误、逻辑漏洞、遗漏与风险，并给出可执行的改进建议。", input, truncateRunes(st.Proposal, 6000)))
		if cerr != nil {
			return nil, fmt.Errorf("第 %d 轮反方发言失败: %w", r, cerr)
		}
		st.Critique = critique
		rec.event(EventNode, rec.turn, map[string]any{"node": fmt.Sprintf("round-%d-con", r), "kind": "debate", "agent": con, "status": "done", "output": truncateRunes(critique, 800)})

		revised, rerr := u.delegate(ctx, rec, pro,
			fmt.Sprintf("## 任务\n%s\n\n## 你的上一版方案\n%s\n\n## 反方意见\n%s\n\n## 你的角色\n你是正方。请据此修订方案，采纳合理意见，对不成立的质疑给出反驳。直接输出修订后的完整方案。",
				input, truncateRunes(st.Proposal, 6000), truncateRunes(critique, 6000)))
		if rerr != nil {
			return nil, fmt.Errorf("第 %d 轮正方修订失败: %w", r, rerr)
		}
		st.Proposal = revised
		st.Round = r
		rec.event(EventNode, rec.turn, map[string]any{"node": fmt.Sprintf("round-%d-pro", r), "kind": "debate", "agent": pro, "status": "done", "output": truncateRunes(revised, 800)})
		rec.checkpoint(fmt.Sprintf(`{"kind":"round","round":%d}`, r))
	}

	// 裁决：优先用监察 Agent，其次自我汇总
	rec.setProgress(88)
	if def.SupervisorKey != "" {
		verdict, verr := u.delegate(ctx, rec, def.SupervisorKey,
			fmt.Sprintf("## 任务\n%s\n\n## 辩论后的最终方案\n%s\n\n## 反方最后意见\n%s\n\n请作为裁决者：采纳成立的意见、修正错误，直接输出面向用户的最终答案。",
				input, truncateRunes(st.Proposal, 6000), truncateRunes(st.Critique, 4000)))
		if verr == nil && strings.TrimSpace(verdict) != "" {
			rec.event(EventSupervise, rec.turn, map[string]any{"agent": pro, "supervisor": def.SupervisorKey, "passed": true, "issues": ""})
			return u.finish(rec, verdict), nil
		}
	}
	rec.turn++
	answer, err := u.chatWith(ctx, def, directSystem(def)+"\n\n下面是正反双方辩论后的方案与反方意见，请给出共识结论，采纳成立的批评。",
		fmt.Sprintf("## 任务\n%s\n\n## 正方最终方案\n%s\n\n## 反方最后意见\n%s", input, truncateRunes(st.Proposal, 6000), truncateRunes(st.Critique, 4000)))
	if err != nil {
		return nil, err
	}
	return u.finish(rec, answer), nil
}

func (u *UseCase) runBlackboard(ctx context.Context, def *AgentDef, input string, rec *Recorder, st *RunState) (*RunResult, error) {
	members := u.memberKeys(def)
	if len(members) == 0 {
		return nil, fmt.Errorf("%w: 黑板（blackboard）模式需要至少一个成员", ErrInvalidDef)
	}
	rounds := clampInt(u.turnBudget(def, 2), 1, 3)

	if st == nil {
		st = newState(input)
	}
	rec.st = st
	if st.Board == "" {
		st.Board = "（空）"
	}
	total := rounds * len(members)
	// Wave = 全局发言序号（0-based）：续跑时跳过已完成发言（Wave 之前的不重跑）
	step := st.Wave

	for r := 1; r <= rounds; r++ {
		for mi, m := range members {
			g := (r-1)*len(members) + mi
			if g < st.Wave {
				continue // 续跑：该发言已完成
			}
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("执行被取消: %w", err)
			}
			step = g
			rec.setProgress(10 + (step+1)*75/total)
			in := fmt.Sprintf("## 目标\n%s\n\n## 黑板（共享状态，第 %d 轮）\n%s\n\n请读取黑板：补充你负责的部分，或修正他人的错误；直接输出你写入黑板的完整内容，不要复述黑板全文。",
				input, r, truncateRunes(st.Board, 6000))
			got, err := u.delegate(ctx, rec, m, in)
			if err != nil {
				rec.event(EventNode, rec.turn, map[string]any{"node": fmt.Sprintf("%s-r%d", m, r), "kind": "blackboard", "agent": m, "status": "failed", "output": truncateRunes(err.Error(), 500)})
				continue
			}
			st.Board += fmt.Sprintf("\n### 第 %d 轮 · %s\n%s", r, m, truncateRunes(got, 3000))
			st.Wave = g + 1
			rec.event(EventNode, rec.turn, map[string]any{"node": fmt.Sprintf("%s-r%d", m, r), "kind": "blackboard", "agent": m, "status": "done", "output": truncateRunes(got, 800)})
			rec.checkpoint(fmt.Sprintf(`{"kind":"round","round":%d,"member":%q}`, r, m))
		}
	}

	rec.setProgress(92)
	rec.turn++
	answer, err := u.chatWith(ctx, def, directSystem(def)+"\n\n下面是多轮协作的黑板内容，请整合成最终答案；冲突处以证据更充分的一方为准。",
		fmt.Sprintf("## 任务\n%s\n\n## 黑板\n%s", input, truncateRunes(st.Board, 12000)))
	if err != nil {
		return nil, err
	}
	return u.finish(rec, answer), nil
}
