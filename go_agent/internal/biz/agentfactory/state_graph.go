package agentfactory

import (
	"context"
	"fmt"
	"strings"
)

// stateList 状态集合：优先用编排图里的 Agent 节点，其次用成员，最后用通用三段
func (u *UseCase) stateList(def *AgentDef) []string {
	states := make([]string, 0, 6)
	if g := ParseFlowGraph(def.Flow); g != nil {
		for _, n := range g.Nodes {
			if n.Kind == FlowNodeAgent && n.AgentKey != "" && !containsStr(states, n.AgentKey) {
				states = append(states, n.AgentKey)
			}
		}
	}
	if len(states) == 0 {
		states = append(states, u.memberKeys(def)...)
	}
	if len(states) == 0 {
		states = []string{"分析", "执行", "校验"}
	}
	return states
}

func isDoneState(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "done", "end", "finish", "output", "完成", "结束", "输出":
		return true
	}
	return false
}

func statePrompt(def *AgentDef, states []string) string {
	var b strings.Builder
	b.WriteString("你是 Agent「")
	b.WriteString(def.Name)
	b.WriteString("」，按固定状态机推进任务：你只负责判断当前该进入哪个状态，不要自由发挥。\n\n## 状态列表（按顺序）\n")
	for i, s := range states {
		fmt.Fprintf(&b, "%d. %s\n", i+1, s)
	}
	b.WriteString(`
## 输出协议
只输出一个 JSON 对象：
{"state":"状态名","note":"进入该状态要做什么"}
任务已经可以交付时：
{"state":"完成","final":"面向用户的最终答案"}

规则：
1. 只能使用状态列表中的状态名，或 "完成"
2. 只能前进，最多回退一次；同一状态连续执行不超过 2 次
3. 信息足够就直接给 final，不要空转`)
	if def.System != "" {
		b.WriteString("\n## 角色设定\n")
		b.WriteString(def.System)
	}
	return b.String()
}

func (u *UseCase) runStateMachine(ctx context.Context, def *AgentDef, input string, rec *Recorder) (*RunResult, error) {
	states := u.stateList(def)
	prompt := statePrompt(def, states)
	maxTurns := clampInt(u.turnBudget(def, 6), 2, 12)
	history := ""
	lastState := ""
	repeat, backs := 0, 0
	lastIdx := -1

	for turn := 1; turn <= maxTurns; turn++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("执行被取消: %w", err)
		}
		rec.turn++
		rec.setProgress(5 + turn*80/maxTurns)
		out, err := u.chatWith(ctx, def, prompt, "## 任务\n"+input+"\n\n## 状态轨迹\n"+history)
		if err != nil {
			return nil, fmt.Errorf("状态判断失败: %w", err)
		}
		var d stateDecision
		if derr := decodeJSONInto(out, &d); derr != nil {
			history += fmt.Sprintf("\n[第 %d 次] 输出不合规，请只输出 JSON。\n", turn)
			continue
		}
		if strings.TrimSpace(d.Final) != "" {
			return u.finish(rec, d.Final), nil
		}
		state := strings.TrimSpace(d.State)
		if isDoneState(state) {
			// 状态机要求结束时没有给 final：让模型在已有轨迹上收敛
			rec.turn++
			answer, aerr := u.chatWith(ctx, def, directSystem(def),
				fmt.Sprintf("## 任务\n%s\n\n## 状态轨迹\n%s\n\n状态机已结束，请输出最终答案。", input, history))
			if aerr != nil {
				return nil, aerr
			}
			return u.finish(rec, answer), nil
		}
		idx := -1
		for i, s := range states {
			if s == state {
				idx = i
			}
		}
		if idx < 0 {
			history += fmt.Sprintf("\n[第 %d 次] 状态「%s」不在列表内，请重选。\n", turn, state)
			continue
		}
		if state == lastState {
			repeat++
			if repeat > 2 {
				history += "\n该状态已重复执行 3 次，请前进或直接给 final。\n"
				repeat = 0
				continue
			}
		} else {
			repeat = 0
		}
		if idx < lastIdx {
			backs++
			if backs > 1 {
				history += "\n不允许再次回退，请前进或给 final。\n"
				continue
			}
		}
		lastIdx = idx
		lastState = state

		rec.event(EventNode, rec.turn, map[string]any{"node": state, "kind": "state", "status": "running", "output": truncateRunes(d.Note, 300)})
		var produced string
		var xerr error
		if containsStr(u.memberKeys(def), state) {
			produced, xerr = u.delegate(ctx, rec, state, fmt.Sprintf("## 总任务\n%s\n\n## 你负责的状态\n%s\n\n%s\n\n请完成该状态的产出并直接给出结果。", input, state, d.Note))
		} else {
			produced, xerr = u.chatWith(ctx, def, "你是 Agent「"+def.Name+"」在状态「"+state+"」下的执行者。只完成本状态的工作，输出可被下一步使用的完整内容，不要输出 JSON。",
				fmt.Sprintf("## 总任务\n%s\n\n## 状态轨迹\n%s\n\n## 本状态要求\n%s\n%s", input, history, state, d.Note))
		}
		if xerr != nil {
			rec.event(EventNode, rec.turn, map[string]any{"node": state, "kind": "state", "status": "failed", "output": truncateRunes(xerr.Error(), 500)})
			history += fmt.Sprintf("\n[%s] 执行失败：%v\n", state, xerr)
			continue
		}
		rec.event(EventNode, rec.turn, map[string]any{"node": state, "kind": "state", "status": "done", "output": truncateRunes(produced, 800)})
		history += fmt.Sprintf("\n[%s] %s\n", state, truncateRunes(produced, 2000))
	}

	// 状态没走完：基于轨迹收敛
	rec.setProgress(92)
	rec.turn++
	answer, err := u.chatWith(ctx, def, directSystem(def),
		fmt.Sprintf("## 任务\n%s\n\n## 状态轨迹\n%s\n\n请基于以上信息直接输出最终答案。", input, history))
	if err != nil {
		return nil, err
	}
	return u.finish(rec, answer), nil
}
