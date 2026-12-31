package agentfactory

// 编排图执行器：按 DAG 调度，串并行可混排。
//
// 执行模型（数据流）：
//   · 入度为 0 的节点以任务原始输入启动
//   · 节点在所有入边都有结论（激活 / 跳过）后进入就绪态
//   · 多入边 = 汇聚：把已激活上游的产出拼成输入
//   · 多出边 = 扇出：出边全部激活，下游并发执行（每一波一起跑）
//   · 条件节点只激活命中分支，未命中分支的下游整段跳过
//   · 输出节点负责最终汇总（交回根 Agent 合成）
//
// 子 Agent 仍走「建子任务 → 内联执行」，任务链路树与串并行编排保持一致；
// 事件记录（delegate / node）在并发波次里按顺序写，避免 Recorder 竞态。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// 边状态
const (
	edgeUndecided = iota
	edgeActive
	edgeDead
)

// 节点状态
const (
	nodeWait = iota
	nodeDone
	nodeSkipped
	// nodeFailed 节点失败 / 挂起：不再就绪，出边不放行（下游整段不执行）
	nodeFailed
)

// 节点状态的持久化形态。用字符串而不是 iota 数字：checkpoint 可能比代码活得久，
// 增删一个状态常量不该让老 checkpoint 被误读成另一个状态。
const (
	nodeStatusWait    = "wait"
	nodeStatusDone    = "done"
	nodeStatusSkipped = "skipped"
	nodeStatusFailed  = "failed"
)

func nodeStatusName(s int) string {
	switch s {
	case nodeDone:
		return nodeStatusDone
	case nodeSkipped:
		return nodeStatusSkipped
	case nodeFailed:
		return nodeStatusFailed
	default:
		return nodeStatusWait
	}
}

// nodeStatusFrom 解析持久化状态；未知值按「未执行」处理（宁可重跑一次）
func nodeStatusFrom(s string) int {
	switch s {
	case nodeStatusDone:
		return nodeDone
	case nodeStatusSkipped:
		return nodeSkipped
	case nodeStatusFailed:
		return nodeFailed
	default:
		return nodeWait
	}
}

// 边状态的持久化形态
const (
	edgeStatusActive = "active"
	edgeStatusDead   = "dead"
)

// nodePersistCap 节点产出写入 checkpoint 的上限（rune）。
// 下游拼输入时最多取 4000 runes，超过这个长度的部分对续跑没有意义。
const nodePersistCap = 8000

// NodeRecord 编排图节点的持久化状态
type NodeRecord struct {
	Status string `json:"status"`
	Output string `json:"output,omitempty"`
	// Branch 条件节点的判定结果（nil = 不是条件节点）
	Branch *bool `json:"branch,omitempty"`
}

type graphRun struct {
	g        *FlowGraph
	outEdges map[string][]int
	inEdges  map[string][]int
	edgeSt   []int
	nodeSt   []int
	outputs  map[string]string // nodeID → 文本产出
	taskIDs  map[string]uint64
	turns    int
}

// runFlowGraph 执行编排图。
//
// 续跑（O2）：RunState.NodeState / EdgeState 记录每个节点与边的决断结果。
// 已完成的节点不再执行、产出直接复用——否则重启一次就把已经发生的
// 外部副作用（发消息、建单、写库）再做一遍。落盘与节点结束在同一处：
// 节点少、波次内串行提交，不需要额外的并发控制。
//
// 每一波推进分四步：收集就绪节点 → 跳过无激活入边的节点 → 并发执行 Agent 节点
// → 串行执行条件 / 输出节点。所有节点决断完（remaining == 0）后取输出节点产出。
func (u *UseCase) runFlowGraph(ctx context.Context, def *AgentDef, g *FlowGraph, input string, rec *Recorder, st *RunState) (*RunResult, error) {
	if err := g.Validate(); err != nil {
		return nil, err
	}
	if st == nil {
		st = newState(input)
	}
	rec.st = st
	r := newGraphRun(g, st)

	sup := u.loadSupervisor(ctx, def.SupervisorKey)

	for r.remaining() > 0 {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("执行被取消: %w", err)
		}
		ready := r.readyNodes()
		if len(ready) == 0 {
			// 剩余节点互相等待（历史脏数据成环）：安全退出
			return nil, fmt.Errorf("%w: 编排图无法推进，可能存在环或断链", ErrInvalidDef)
		}

		// 1) 没有激活入边的节点直接跳过，并把出边置死
		wave := r.skipInactive(ready, st, rec)

		// 2) 分出 Agent 节点与其它节点（Agent 先建子任务再并发跑）
		agentIdx, otherIdx := r.splitWave(wave)
		if err := u.runAgentWave(ctx, def, input, rec, st, sup, r, agentIdx); err != nil {
			return nil, err
		}

		// 3) 条件 / 输出节点（轻量，串行执行）
		if err := u.runLightNodes(ctx, def, input, rec, st, r, otherIdx); err != nil {
			return nil, err
		}
	}

	// 输出节点产出即最终答案；没有到达输出节点（条件全跳过）时退回汇总全部产出
	final := r.outputs[r.outputNode()]
	if strings.TrimSpace(final) == "" {
		final = r.fallbackAnswer(def, input)
	}
	if strings.TrimSpace(final) == "" {
		return nil, fmt.Errorf("编排执行完成但没有产生输出")
	}
	return &RunResult{Answer: final, Turns: r.turns + 1}, nil
}

// newGraphRun 建立一次图执行的运行时状态：节点 / 边索引 + checkpoint 恢复。
func newGraphRun(g *FlowGraph, st *RunState) *graphRun {
	r := &graphRun{
		g:        g,
		outEdges: make(map[string][]int, len(g.Nodes)),
		inEdges:  make(map[string][]int, len(g.Nodes)),
		edgeSt:   make([]int, len(g.Edges)),
		nodeSt:   make([]int, len(g.Nodes)),
		outputs:  make(map[string]string, len(g.Nodes)),
		taskIDs:  make(map[string]uint64, len(g.Nodes)),
	}
	for i, e := range g.Edges {
		r.outEdges[e.From] = append(r.outEdges[e.From], i)
		r.inEdges[e.To] = append(r.inEdges[e.To], i)
	}
	r.restore(st) // 已完成的节点直接复用产出，不再执行（副作用只发生一次）
	return r
}

// remaining 尚未决断（wait）的节点数
func (r *graphRun) remaining() int {
	n := 0
	for _, s := range r.nodeSt {
		if s == nodeWait {
			n++
		}
	}
	return n
}

// readyNodes 收集就绪节点：所有入边都已决断（激活 / 置死）
func (r *graphRun) readyNodes() []int {
	ready := make([]int, 0, len(r.g.Nodes))
	for i := range r.g.Nodes {
		if r.nodeSt[i] != nodeWait {
			continue
		}
		resolved := true
		for _, ei := range r.inEdges[r.g.Nodes[i].ID] {
			if r.edgeSt[ei] == edgeUndecided {
				resolved = false
				break
			}
		}
		if resolved {
			ready = append(ready, i)
		}
	}
	return ready
}

// splitWave 把本波节点分成「Agent 节点」与「轻量节点（条件 / 输出 / 其他）」
func (r *graphRun) splitWave(wave []int) (agentIdx, otherIdx []int) {
	agentIdx = make([]int, 0, len(wave))
	otherIdx = make([]int, 0, len(wave))
	for _, i := range wave {
		if r.g.Nodes[i].Kind == FlowNodeAgent {
			agentIdx = append(agentIdx, i)
		} else {
			otherIdx = append(otherIdx, i)
		}
	}
	return agentIdx, otherIdx
}

// skipInactive 没有激活入边的节点直接跳过、出边置死；返回进入执行阶段的节点。
func (r *graphRun) skipInactive(ready []int, st *RunState, rec *Recorder) []int {
	wave := make([]int, 0, len(ready))
	for _, i := range ready {
		if r.hasActiveInput(i) {
			wave = append(wave, i)
			continue
		}
		node := r.g.Nodes[i]
		r.nodeSt[i] = nodeSkipped
		r.resolveEdges(i, outSkipped, nil)
		r.save(st, rec, i)
		rec.event(EventNode, rec.turn, map[string]any{"node": node.ID, "kind": node.Kind, "status": "skipped"})
	}
	return wave
}

// save 落一份节点 + 边 + 产出的快照（同一次写入，避免"节点已完成、边未决断"的中间态）。
func (r *graphRun) save(st *RunState, rec *Recorder, i int) {
	if st.NodeState == nil {
		st.NodeState = map[string]NodeRecord{}
	}
	if st.EdgeState == nil {
		st.EdgeState = map[int]string{}
	}
	node := r.g.Nodes[i]
	nr := st.NodeState[node.ID]
	nr.Status = nodeStatusName(r.nodeSt[i])
	// 落盘上限：下游拼输入时本来就截到 4000 runes，存全量只会让
	// 每个节点快照都背上几 KB 的历史产出（60 节点 × 每次快照）
	nr.Output = truncateRunes(r.outputs[node.ID], nodePersistCap)
	st.NodeState[node.ID] = nr
	for _, ei := range r.outEdges[node.ID] {
		switch r.edgeSt[ei] {
		case edgeActive:
			st.EdgeState[ei] = edgeStatusActive
		case edgeDead:
			st.EdgeState[ei] = edgeStatusDead
		}
	}
	rec.checkpoint(fmt.Sprintf(`{"kind":"node","node":%q,"status":%q}`, node.ID, nr.Status))
}

// preparedAgent 已建好子任务的 Agent 节点（等待并发执行）
type preparedAgent struct {
	idx    int
	task   *Task
	member *AgentDef
	input  string
	create error
}

// runAgentWave 并发执行本波的 Agent 节点：先建子任务，再按并发闸门执行，
// 最后串行落结果与监察（监察串行，避免并发打爆配额）。
func (u *UseCase) runAgentWave(ctx context.Context, def *AgentDef, input string, rec *Recorder, st *RunState, sup *AgentDef, r *graphRun, agentIdx []int) error {
	preps := make([]preparedAgent, len(agentIdx))
	for k, i := range agentIdx {
		node := r.g.Nodes[i]
		in := r.nodeInput(i, input)
		child, member, err := u.createChildTask(ctx, rec.task, node.AgentKey, in, rec)
		preps[k] = preparedAgent{idx: i, task: child, member: member, input: in, create: err}
		if err != nil {
			rec.event(EventNode, rec.turn, map[string]any{"node": node.ID, "kind": node.Kind, "agent": node.AgentKey, "status": "error", "error": err.Error()})
		}
	}

	answers := make([]string, len(preps))
	errs := make([]error, len(preps))
	// 并发闸门：一个 20 节点的 DAG 不会同时拉起 20 个 Agent 烧 token，
	// 超出上限的节点排队等信号量（串行化但不改变 DAG 语义）。
	sem := make(chan struct{}, u.parallelLimit())
	var wg sync.WaitGroup
	for k := range preps {
		if preps[k].create != nil {
			continue
		}
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			answers[k], errs[k] = u.executeTaskNow(ctx, preps[k].task, preps[k].member)
		}(k)
	}
	wg.Wait()

	for k, p := range preps {
		if err := u.applyAgentResult(ctx, rec, st, sup, r, p, answers[k], errs[k]); err != nil {
			return err
		}
	}
	return nil
}

// applyAgentResult 落一个 Agent 节点的执行结果：失败 / 审批挂起 / 成功三条路径。
func (u *UseCase) applyAgentResult(ctx context.Context, rec *Recorder, st *RunState, sup *AgentDef, r *graphRun, p preparedAgent, ans string, err error) error {
	i := p.idx
	node := r.g.Nodes[i]
	if p.create != nil {
		// 子任务都没建起来：节点失败，出边只放行显式声明的 failure/always
		r.outputs[node.ID] = "[执行失败] " + p.create.Error()
		r.nodeSt[i] = nodeFailed
		r.resolveEdges(i, outFailed, nil)
		r.save(st, rec, i)
		rec.event(EventNode, rec.turn, map[string]any{
			"node": node.ID, "kind": node.Kind, "agent": node.AgentKey,
			"status": "error", "error": p.create.Error(),
		})
		return nil
	}
	if err != nil {
		// 子任务挂起等审批：节点既不算完成也不出边（下游不激活），
		// 整张图立刻停下。把它写成「节点完成 + [执行失败] 文本」会让
		// 下游带着残缺上下文继续跑，等于审批没批就把后续动作做了。
		if errors.Is(err, ErrApprovalNeeded) {
			r.nodeSt[i] = nodeFailed
			// 挂起也落盘：重启后这个节点仍是 failed（不重跑、不激活下游），
			// 等人批的是子任务，父图不能自己往前跑
			r.save(st, rec, i)
			rec.event(EventNode, rec.turn, map[string]any{
				"node": node.ID, "kind": node.Kind, "agent": node.AgentKey,
				"child_task_id": p.task.ID, "status": "paused",
				"error": "等待人工审批",
			})
			return childApprovalError(p.task, node.AgentKey)
		}
		// 普通失败：节点标 failed（不是 done），默认出边全部置死。
		// 旧实现把失败伪装成「节点完成 + 失败文本」并激活所有下游，
		// 下游 Agent 会把上一跳的报错当成正常输入继续干活（甚至产生副作用）。
		r.outputs[node.ID] = "[执行失败] " + err.Error()
		if p.task != nil {
			r.taskIDs[node.ID] = p.task.ID
		}
		r.nodeSt[i] = nodeFailed
		r.resolveEdges(i, outFailed, nil)
		r.save(st, rec, i)
		rec.event(EventNode, rec.turn, map[string]any{
			"node": node.ID, "kind": node.Kind, "agent": node.AgentKey,
			"child_task_id": p.task.ID, "status": "error",
			"error": truncateRunes(err.Error(), 400),
		})
		return nil
	}

	if sup != nil {
		if v := u.superviseMember(ctx, rec.task, sup, node.AgentKey, p.input, ans, rec); v != nil {
			if v.Passed {
				ans += "\n[监察] 通过"
			} else {
				ans += fmt.Sprintf("\n[监察] 未通过：%s；建议：%s", truncateRunes(v.Issues, 300), truncateRunes(v.Suggest, 200))
			}
		}
	}
	r.outputs[node.ID] = ans
	r.taskIDs[node.ID] = p.task.ID
	r.turns++
	r.nodeSt[i] = nodeDone
	r.resolveEdges(i, outSuccess, nil)
	r.save(st, rec, i)
	rec.event(EventNode, rec.turn, map[string]any{
		"node": node.ID, "kind": node.Kind, "agent": node.AgentKey,
		"child_task_id": p.task.ID, "status": "done",
		"output": truncateRunes(ans, 600),
	})
	return nil
}

// runLightNodes 串行执行本波的条件 / 输出 / 其他节点。
func (u *UseCase) runLightNodes(ctx context.Context, def *AgentDef, input string, rec *Recorder, st *RunState, r *graphRun, otherIdx []int) error {
	for _, i := range otherIdx {
		node := r.g.Nodes[i]
		in := r.nodeInput(i, input)
		switch node.Kind {
		case FlowNodeCondition:
			u.runConditionNode(ctx, node, in, i, r, rec, st)
		case FlowNodeOutput:
			ans, err := u.graphFinalize(ctx, def, input, in)
			if err != nil {
				return err
			}
			r.outputs[node.ID] = ans
			r.nodeSt[i] = nodeDone
			r.resolveEdges(i, outSuccess, nil)
			r.save(st, rec, i)
			r.turns++
			rec.event(EventNode, rec.turn, map[string]any{"node": node.ID, "kind": node.Kind, "status": "done"})
		default:
			r.nodeSt[i] = nodeSkipped
			r.resolveEdges(i, outSkipped, nil)
			r.save(st, rec, i)
		}
	}
	return nil
}

// runConditionNode 条件节点：判定结果决定哪条分支被激活；判定失败按节点失败处理，
// 只放行显式声明的 failure / always 边，不猜分支。
func (u *UseCase) runConditionNode(ctx context.Context, node FlowNode, in string, i int, r *graphRun, rec *Recorder, st *RunState) {
	pass, err := u.evalCondition(ctx, node.Cond, in)
	if err != nil {
		// 判断失败不等于「条件不成立」：节点标失败、出边按失败语义
		// 决断（只有 when=failure/always 的边放行），不猜分支。
		r.outputs[node.ID] = "[执行失败] 条件判断失败：" + err.Error()
		r.nodeSt[i] = nodeFailed
		r.resolveEdges(i, outFailed, nil)
		r.save(st, rec, i)
		rec.event(EventNode, rec.turn, map[string]any{
			"node": node.ID, "kind": node.Kind, "status": "error",
			"error": truncateRunes(err.Error(), 400),
		})
		return
	}
	branch := "false"
	if pass {
		branch = "true"
	}
	r.outputs[node.ID] = in // 条件节点透传上游，供分支下游使用
	r.nodeSt[i] = nodeDone
	r.resolveEdges(i, outSuccess, &pass)
	if st.NodeState == nil {
		st.NodeState = map[string]NodeRecord{}
	}
	nr := st.NodeState[node.ID]
	nr.Branch = &pass // 判定结果入档：重启后能回答"走了哪条分支"
	st.NodeState[node.ID] = nr
	r.save(st, rec, i)
	rec.event(EventNode, rec.turn, map[string]any{
		"node": node.ID, "kind": node.Kind, "status": "condition",
		"branch": branch, "input": truncateRunes(in, 400),
	})
}
