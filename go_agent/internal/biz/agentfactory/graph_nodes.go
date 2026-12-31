package agentfactory

import (
	"context"
	"fmt"
	"strings"
)

// restore 把 checkpoint 里的节点 / 边状态装回运行时，返回已完成（不必再跑）的节点数。
//
// 语义按状态分三种：
//
//	done / skipped  复用：副作用已经发生（或分支已判定），不能再做一遍
//	failed          重试：失败的节点在重新提交时应该再跑一次，同时清掉它上次
//	                留下的出边判定——否则重试成功了，下游还因为"边已置死"不启动
//	wait            不动
//
// 只认「节点 ID 还在、边下标还在范围内」的记录：编排图被改过（删节点、重连线）时，
// 老 checkpoint 直接忽略，宁可整张图重跑，也不能拿着对不上的状态继续。
func (r *graphRun) restore(st *RunState) int {
	if st == nil || len(st.NodeState) == 0 {
		return 0
	}
	done := 0
	for i, n := range r.g.Nodes {
		rec, ok := st.NodeState[n.ID]
		if !ok {
			continue
		}
		status := nodeStatusFrom(rec.Status)
		switch status {
		case nodeWait:
			continue
		case nodeFailed:
			delete(st.NodeState, n.ID)
			for _, ei := range r.outEdges[n.ID] {
				delete(st.EdgeState, ei)
				r.edgeSt[ei] = edgeUndecided
			}
			continue
		}
		r.nodeSt[i] = status
		r.outputs[n.ID] = rec.Output
		if status == nodeDone {
			done++
		}
	}
	for ei, s := range st.EdgeState {
		if ei < 0 || ei >= len(r.edgeSt) {
			continue
		}
		switch s {
		case edgeStatusActive:
			r.edgeSt[ei] = edgeActive
		case edgeStatusDead:
			r.edgeSt[ei] = edgeDead
		}
	}
	return done
}

// hasActiveInput 是否存在已激活入边；无入边的入口节点视作激活
func (r *graphRun) hasActiveInput(i int) bool {
	ins := r.inEdges[r.g.Nodes[i].ID]
	if len(ins) == 0 {
		return true
	}
	for _, ei := range ins {
		if r.edgeSt[ei] == edgeActive {
			return true
		}
	}
	return false
}

// nodeInput 汇聚上游产出；入口节点用任务原始输入
func (r *graphRun) nodeInput(i int, input string) string {
	ins := r.inEdges[r.g.Nodes[i].ID]
	if len(ins) == 0 {
		return input
	}
	type part struct{ key, text string }
	parts := make([]part, 0, len(ins))
	for _, ei := range ins {
		if r.edgeSt[ei] != edgeActive {
			continue
		}
		from := r.g.Edges[ei].From
		text := strings.TrimSpace(r.outputs[from])
		if text == "" {
			continue
		}
		key := from
		for _, n := range r.g.Nodes {
			if n.ID == from {
				if n.AgentKey != "" {
					key = n.AgentKey
				} else if n.Label != "" {
					key = n.Label
				}
				break
			}
		}
		parts = append(parts, part{key: key, text: text})
	}
	if len(parts) == 0 {
		return input
	}
	if len(parts) == 1 {
		// 单上游：保留任务上下文 + 上游产出
		return fmt.Sprintf("%s\n\n## 上游产出（%s）\n%s", input, parts[0].key, truncateRunes(parts[0].text, 4000))
	}
	var b strings.Builder
	b.WriteString(input)
	b.WriteString("\n\n## 并行上游产出\n")
	for _, p := range parts {
		fmt.Fprintf(&b, "\n### %s\n%s\n", p.key, truncateRunes(p.text, 3000))
	}
	return b.String()
}

// nodeOutcome 节点结束状态：决定出边怎么决断
type nodeOutcome int

const (
	outSuccess nodeOutcome = iota
	outFailed
	outSkipped
)

// resolveEdges 出边决断。
//
// 语义刻意收紧（P1-06）：只有「成功」才默认放行下游。旧实现无论节点是
// 完成、失败还是跳过，都调用 resolveEdges(i, nil) 把全部出边置为激活——
// 于是一个 Agent 失败后，下游 Agent 会把 "[执行失败] ..." 这段文本当成
// 正常上游输入继续干活，失败因此被静默吞掉。
//
//	成功        When 为空 / success / always → 放行；条件节点按 true/false 分支
//	失败        只放行显式声明的 failure / always 边，其余置死
//	跳过        全部置死（未命中的分支整段不执行）
//
// 「失败也要继续」必须写成 when: "failure" 或 "always"，把意图显式化。
func (r *graphRun) resolveEdges(i int, outcome nodeOutcome, branch *bool) {
	node := r.g.Nodes[i]
	for _, ei := range r.outEdges[node.ID] {
		e := r.g.Edges[ei]
		when := strings.ToLower(strings.TrimSpace(e.When))
		if when == "" {
			if branch != nil {
				when = "true" // 条件节点的默认出边算「命中分支」
			} else {
				when = "success"
			}
		}
		active := false
		switch outcome {
		case outSuccess:
			switch when {
			case "success", "always":
				active = true
			case "true":
				active = branch == nil || *branch
			case "false":
				active = branch != nil && !*branch
			}
		case outFailed:
			active = when == "failure" || when == "always"
		case outSkipped:
			active = false
		}
		if active {
			r.edgeSt[ei] = edgeActive
		} else {
			r.edgeSt[ei] = edgeDead
		}
	}
}

// outputNode 唯一输出节点 id
func (r *graphRun) outputNode() string {
	for _, n := range r.g.Nodes {
		if n.Kind == FlowNodeOutput {
			return n.ID
		}
	}
	return ""
}

// evalCondition 条件判断：规则本地算，LLM 模式走模型判定。
//
// 判断失败必须显式返回错误：条件节点决定「哪条分支被激活」，把失败当成
// false 会让未命中分支照常执行（等于猜了一个答案还继续跑），
// 调用方据此把节点标 failed、出边按失败语义决断。
func (u *UseCase) evalCondition(ctx context.Context, c *FlowCond, input string) (bool, error) {
	if c == nil {
		return true, nil
	}
	if c.Mode != CondModeLLM {
		return evalCond(c, input)
	}
	if u.chat == nil {
		return false, fmt.Errorf("条件节点配置为模型判断，但当前没有可用模型")
	}
	question := strings.TrimSpace(c.Question)
	if question == "" {
		return false, fmt.Errorf("条件节点配置为模型判断，但缺少判断问题")
	}
	system := `你是流程编排里的条件判断器。根据给定材料回答一个问题，只输出 YES 或 NO，不要任何解释。`
	user := fmt.Sprintf("## 判断问题\n%s\n\n## 材料\n%s", question, truncateRunes(input, 6000))
	ans, err := u.chat.ChatTemp(ctx, system, user, 0)
	if err != nil {
		return false, fmt.Errorf("条件判断调用模型失败: %w", err)
	}
	pass, ok := parseYesNo(ans)
	if !ok {
		return false, fmt.Errorf("条件判断未得到明确结论（模型输出：%s）", truncateRunes(strings.TrimSpace(ans), 80))
	}
	return pass, nil
}

// parseYesNo 解析模型的是/否判断；无法判定时 ok=false（由调用方转成显式错误）。
//
// 两种结论同时出现（"YES 也可以是 NO"）按无法判定处理：条件节点决定走哪条分支，
// 拿不准的时候必须报错让人看，不能挑一个更容易解析的当结论。
func parseYesNo(ans string) (bool, bool) {
	up := strings.ToUpper(strings.TrimSpace(ans))
	if up == "" {
		return false, false
	}
	hasYes := strings.Contains(up, "YES") || strings.Contains(up, "是")
	hasNo := strings.Contains(up, "NO") || strings.Contains(up, "否")
	if hasYes && hasNo {
		return false, false
	}
	switch {
	case strings.HasPrefix(up, "YES"), strings.HasPrefix(up, "是"):
		return true, true
	case strings.HasPrefix(up, "NO"), strings.HasPrefix(up, "否"), strings.HasPrefix(up, "不是"):
		return false, true
	case hasYes:
		return true, true
	case hasNo:
		return false, true
	}
	return false, false
}

// graphFinalize 输出节点：交回根 Agent 汇总成面向用户的答案
func (u *UseCase) graphFinalize(ctx context.Context, def *AgentDef, input, upstream string) (string, error) {
	system := def.System
	if system == "" {
		system = "你是多 Agent 协作的根 Agent「" + def.Name + "」。"
	}
	system += `

## 汇总要求
下面是编排链路汇总上来的产出（含并行分支与监察意见）。请综合成最终答案：
1. 直接输出面向用户的结论，不要罗列过程，不要输出 JSON
2. 分支之间冲突时说明取舍理由；失败分支如实说明，不要编造
3. 内容较多时用简洁的分点结构`
	user := fmt.Sprintf("## 任务\n%s\n\n## 汇总材料\n%s", input, truncateRunes(upstream, 12000))
	return u.chatWith(ctx, def, system, user)
}

// fallbackAnswer 未到达输出节点时的兜底：拼接所有已执行节点产出
func (r *graphRun) fallbackAnswer(def *AgentDef, input string) string {
	var b strings.Builder
	b.WriteString("## 任务\n")
	b.WriteString(input)
	b.WriteString("\n\n## 已执行节点产出\n")
	for _, n := range r.g.Nodes {
		text := strings.TrimSpace(r.outputs[n.ID])
		if text == "" {
			continue
		}
		label := n.AgentKey
		if label == "" {
			label = n.Label
		}
		if label == "" {
			label = n.ID
		}
		fmt.Fprintf(&b, "\n### %s\n%s\n", label, truncateRunes(text, 2000))
	}
	return b.String()
}
