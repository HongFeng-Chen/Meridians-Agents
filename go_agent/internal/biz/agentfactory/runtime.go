package agentfactory

// AgentRuntime：通用执行引擎，读 AgentDef 实例化执行。
//
// 执行图（架构模式，见 graphs.go）：
//   - simple         单轮直答
//   - react          思考→行动→观察 循环（LLM 文本协议，最多 maxTurns 轮）
//   - plan_execute   规划-执行分离（先计划再逐步执行，失败重规划）
//   - reflexion      执行→评估→反思→重试
//   - router         意图路由到技能/成员，不做自由循环
//   - self_ask       自问自答（拆子问题逐个回答再汇总）
//   - function_call  原生单步工具调用（无思考文本）
//   - state_machine  固定状态流转，模型只做状态判断
//   - orchestrator / hierarchical / debate / blackboard  多 Agent 协作
//
// 中间件链：audit 恒开启——每轮思考/能力调用/结果/委派/最终答案全部落 trace 事件，
// 支撑任务链路检索与实时状态。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go_agent/internal/pkg/budget"

	"go_agent/internal/biz/history"
	"go_agent/internal/biz/llm"
)

// checkpoint 步骤副本 / 父状态统一的落盘点
func (w *waveCommit) checkpoint(r *Recorder, cursor string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := decodeApprovalCursor(cursor); ok {
		w.pauseCursor = cursor // 挂起游标粘住，见字段注释
	}
	state := r.st
	if state != w.st {
		merged := *state
		merged.Steps = w.st.Steps
		merged.Done = append([]string(nil), w.st.Done...)
		merged.StepIdx = w.st.StepIdx
		merged.Replans = w.st.Replans
		merged.StepState = copyStepState(w.st.StepState)
		merged.MemberOut = copyStringMap(w.st.MemberOut)
		merged.Turn = r.turn
		merged.Cursor = cursor
		state = &merged
	} else {
		w.st.Turn = r.turn
		w.st.Cursor = cursor
	}
	w.saveLocked(r, state, cursor)
}

// —— system 提示词 ——

// buildSystemPrompt 组装系统提示词。
//
// 排版刻意「稳定在前、易变在后」：输出协议对所有 Agent 完全一致，放在最前面，
// 多任务/多 Agent 场景下请求前缀尽可能长地保持一致，命中率最高的前缀缓存
// （DashScope context cache / OpenAI 自动缓存）能省下大量输入 token；
// 角色设定与能力列表随 Agent 变化，放在后面。
// caps 为**生效**的能力清单（委派子任务用交集结果，其他用定义白名单）：
// 模型只应看到自己真的能调的能力，否则它会反复尝试一个必被拒绝的工具。
func (u *UseCase) buildSystemPrompt(ctx context.Context, def *AgentDef, caps []string) (string, error) {
	schemas, err := u.catalog.Schemas(ctx)
	if err != nil {
		return "", err
	}
	// 只保留白名单内的能力
	allowed := make(map[string]struct{}, len(caps))
	for _, c := range caps {
		allowed[c] = struct{}{}
	}
	var b strings.Builder

	// —— 稳定前缀：输出协议（所有 Agent 共享，利于前缀缓存命中）——
	b.WriteString(`## 输出协议（严格遵守）
每次只输出一个 JSON 对象，不要输出其他文字：

思考并行动：
{"thought": "简短推理", "action": {"name": "能力名", "args": {}}}

给出最终答案：
{"thought": "简短推理", "final": "面向用户的完整答案"}

规则：
1. args 必须是对象，符合能力参数示例
2. 只能使用上面列出的能力，不要编造
3. 信息足够就立即输出 final，不要空转
4. final 必须是最终答案本身，不要再调用能力
`)

	// —— 易变段：角色 ——
	b.WriteString("\n## 角色\n你是 Agent「")
	b.WriteString(def.Name)
	b.WriteString("」。\n")
	if def.Description != "" {
		b.WriteString("职责：")
		b.WriteString(def.Description)
		b.WriteString("\n")
	}
	if def.System != "" {
		b.WriteString("\n## 角色设定\n")
		b.WriteString(def.System)
		b.WriteString("\n")
	}
	b.WriteString("\n## 可用能力\n")
	if len(caps) == 0 {
		b.WriteString("（无外部能力，直接思考作答）\n")
	} else {
		for _, s := range schemas {
			if _, ok := allowed[s.Name]; !ok {
				continue
			}
			// 参数示例只截取前 200 字符：超长示例对生成质量无益还烧 token
			fmt.Fprintf(&b, "- %s（%s）：%s\n  参数示例: %s\n", s.Name, s.Type, s.Description, truncateRunes(s.ArgsExample, 200))
		}
	}
	return b.String(), nil
}

// —— LLM 输出解析 ——

type llmAction struct {
	Thought string `json:"thought"`
	Final   string `json:"final"`
	Action  struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"action"`
}

// parseLLMJSON 从模型输出中提取第一个平衡的 JSON 对象并解析
func parseLLMJSON(text string) (*llmAction, error) {
	obj, ok := extractJSONObject(text)
	if !ok {
		return nil, fmt.Errorf("输出中没有完整的 JSON 对象")
	}
	var act llmAction
	if err := json.Unmarshal([]byte(obj), &act); err != nil {
		return nil, fmt.Errorf("JSON 解析失败: %w", err)
	}
	return &act, nil
}

// extractJSONObject 截取第一个括号平衡的 JSON 对象（容忍模型输出前后的解释文字）
func extractJSONObject(text string) (string, bool) {
	start := strings.Index(text, "{")
	if start < 0 {
		return "", false
	}
	depth := 0
	inStr := false
	esc := false
	for i := start; i < len(text); i++ {
		ch := text[i]
		if esc {
			esc = false
			continue
		}
		switch {
		case inStr && ch == '\\':
			esc = true
		case ch == '"':
			inStr = !inStr
		case inStr:
		case ch == '{':
			depth++
		case ch == '}':
			depth--
			if depth == 0 {
				return text[start : i+1], true
			}
		}
	}
	return "", false
}

// decodeJSONInto 提取 JSON 对象并解析到任意结构（各架构模式的协议输出共用）
func decodeJSONInto(text string, v any) error {
	obj, ok := extractJSONObject(text)
	if !ok {
		return fmt.Errorf("输出中没有完整的 JSON 对象")
	}
	if err := json.Unmarshal([]byte(obj), v); err != nil {
		return fmt.Errorf("JSON 解析失败: %w", err)
	}
	return nil
}

// —— 执行图 ——

// runGraph 执行 Agent：按 GraphType 分派执行图
func (u *UseCase) runGraph(ctx context.Context, def *AgentDef, input string, rec *Recorder) (*RunResult, error) {
	// 把任务身份塞进 context：llm.Manager 记录调用历史时取出，
	// 每次 LLM 调用都能关联到 task_id / agent_key（子任务在此覆盖父任务的元数据）；
	// history.WithTask 同理：任务内的 MCP 调用 / 技能使用 / 各类召回自动关联本任务
	ctx = llm.WithMeta(ctx, llm.CallMeta{
		TaskID:   rec.task.ID,
		AgentKey: def.AgentKey,
		Purpose:  "agentfactory." + graphPurpose(def.GraphType),
	})
	ctx = history.WithTask(ctx, rec.task.ID, def.AgentKey)
	// 运行预算：根任务按配置领取一份，子任务沿用父任务的（Ensure 幂等）——
	// 于是一个任务树的全部 LLM 调用共享同一份额度，而不是每个子任务各领一份。
	ctx = budget.Ensure(ctx, u.opt.BudgetTokens, u.opt.BudgetCalls)
	// 任务来自会话编排时回填会话身份：worker ctx 派生自 Background 从头没有 conv，
	// 若不回填，任务内的 MCP / 记忆 / RAG 落 op_histories 时 conv_id 为空，
	// 会话链路时间线看不到这些调用。WithTask 已改为读改写，此处顺序不再敏感，但先 Task 后 Conv 最稳。
	if rec.task.ConvID != "" {
		ctx = history.WithConv(ctx, rec.task.ConvID)
	}
	// 自动编排：graph_type=auto、多 Agent 图缺成员、或开了 auto_compose 时，
	// 先让 LLM 判定架构与成员并落库（每任务一次，结果记 orchestrate 事件）。
	if composed := u.ensureOrchestration(ctx, def, input, rec); composed != nil && composed != def {
		def = composed
	}
	// 恢复（O2）：读最新 checkpoint 反序列化 RunState。无 checkpoint → nil（全新执行）。
	// 命中时轮次计数与 checkpoint 序号延续，落 resume 事件；审批批准过的能力保留放行。
	st := u.loadRunState(ctx, rec, input)
	// 编排图优先：flow 里有节点时按 DAG 执行（串并行可混排 + 条件分支）。
	// DAG 也续跑：节点级 checkpoint 记录"哪些节点已完成、边怎么决断"，
	// 重启后已完成节点不再执行（否则重启一次就把外部副作用再做一遍）。
	if g := ParseFlowGraph(def.Flow); g != nil && len(g.Nodes) > 1 {
		return u.runFlowGraph(ctx, def, g, input, rec, st)
	}
	// 显式编排（串行/并行）：成员任务 + 汇总 + 监察
	if (def.Orchestration == OrchestrationSerial || def.Orchestration == OrchestrationParallel) && len(def.Members) > 0 {
		return u.runWorkflow(ctx, def, input, rec, st)
	}
	switch def.GraphType {
	case GraphSimple:
		return u.runSimple(ctx, def, input, rec)
	case GraphReact, "", GraphAuto: // auto 已在 ensureOrchestration 里解析成具体图，这里只是兜底
		return u.runReact(ctx, def, input, rec, st)
	case GraphPlanExecute:
		return u.runPlanExecute(ctx, def, input, rec, st)
	case GraphReflexion:
		return u.runReflexion(ctx, def, input, rec)
	case GraphRouter:
		return u.runRouter(ctx, def, input, rec)
	case GraphSelfAsk:
		return u.runSelfAsk(ctx, def, input, rec)
	case GraphFuncCall:
		return u.runFunctionCall(ctx, def, input, rec)
	case GraphStateMachine:
		return u.runStateMachine(ctx, def, input, rec)
	case GraphOrchestrator:
		return u.runOrchestrator(ctx, def, input, rec, false, st)
	case GraphHierarchical:
		return u.runOrchestrator(ctx, def, input, rec, true, st)
	case GraphDebate:
		return u.runDebate(ctx, def, input, rec, st)
	case GraphBlackboard:
		return u.runBlackboard(ctx, def, input, rec, st)
	default:
		return nil, fmt.Errorf("%w: 未知执行图 %q", ErrInvalidDef, def.GraphType)
	}
}

// loadRunState 读最新 checkpoint 还原执行状态；无 checkpoint / 状态损坏返回 nil。
// 输入不一致（防御：重试不应改输入，但万一）也按无状态处理——从头执行。
func (u *UseCase) loadRunState(ctx context.Context, rec *Recorder, input string) *RunState {
	cp, err := u.repo.LatestCheckpoint(ctx, rec.task.ID)
	if err != nil || cp == nil || cp.State == "" {
		return nil
	}
	st := decodeState(cp.State)
	if st == nil {
		return nil
	}
	if st.Goal != "" && st.Goal != input {
		return nil
	}
	rec.turn = st.Turn
	rec.cpSeq = cp.Seq
	rec.st = st
	rec.event(EventResume, rec.turn, map[string]any{"seq": cp.Seq, "cursor": cp.Cursor})
	return st
}

// graphPurpose LLM 调用记录的用途标记（等于执行图名，便于按架构统计模型开销）
func graphPurpose(gt string) string {
	if gt == "" {
		return GraphReact
	}
	return gt
}

// runSimple 单轮直答
func (u *UseCase) runSimple(ctx context.Context, def *AgentDef, input string, rec *Recorder) (*RunResult, error) {
	system := def.System
	if system == "" {
		system = "你是 Agent「" + def.Name + "」。" + def.Description
	}
	answer, err := u.chatWith(ctx, def, system, input)
	if err != nil {
		return nil, err
	}
	rec.turn = 1
	rec.event(EventFinal, 1, map[string]any{"answer": answer})
	return &RunResult{Answer: answer, Turns: 1}, nil
}

// chatWith 按定义选数据源与模型：
// LLMSource 非空时优先用该数据源（不可用/调用失败由 Manager 回退 default 链路），
// LLMModel 非空时在提示词头部声明期望模型。
func (u *UseCase) chatWith(ctx context.Context, def *AgentDef, system, user string) (string, error) {
	return u.chatWithOpts(ctx, def, system, user, 0.3, false)
}

// chatWithOpts 带生成参数的 chatWith：temperature 显式传入（规划 0.2 / 执行 0.3 /
// 抽取 0）；jsonMode 走 response_format json_object 强制 JSON 输出，省掉
// 「输出不合规 → 喂回自纠」的整轮重试（数据源不支持时由 Manager 自动降级）。
func (u *UseCase) chatWithOpts(ctx context.Context, def *AgentDef, system, user string, temperature float64, jsonMode bool) (string, error) {
	if u.chat == nil {
		return "", ErrNoChatter
	}
	// 预算闸门：宁可提前收敛，也不要「明知超额还发一次请求」
	if err := budget.From(ctx).Check(); err != nil {
		return "", err
	}
	if def.LLMModel != "" {
		system = "[期望模型: " + def.LLMModel + "]\n" + system
	}
	return u.chat.ChatOpts(ctx, llm.ChatOptions{
		System:      system,
		User:        user,
		Source:      def.LLMSource,
		Temperature: temperature,
		JSONMode:    jsonMode,
	})
}

// runReact ReAct 循环
func (u *UseCase) runReact(ctx context.Context, def *AgentDef, input string, rec *Recorder, st *RunState) (*RunResult, error) {
	system, err := u.buildSystemPrompt(ctx, def, effectiveCapabilities(rec.task, def))
	if err != nil {
		return nil, err
	}
	return u.runToolLoop(ctx, def, system, "## 任务\n"+input+"\n\n## 执行记录\n", u.turnBudget(def, 12), rec, st)
}

// turnBudget 轮数预算：未配置时用兜底值
func (u *UseCase) turnBudget(def *AgentDef, fallback int) int {
	if def.MaxTurns > 0 {
		return def.MaxTurns
	}
	return fallback
}
