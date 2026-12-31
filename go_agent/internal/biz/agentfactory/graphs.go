package agentfactory

// 执行图（Agent 架构模式）实现。
//
// 所有模式共用两件基础设施：runToolLoop（工具循环）与 runChildTask（委派子 Agent），
// 差别只在「谁来决定下一步」：
//
//	plan_execute  计划驱动：先出完整计划，再逐步执行，步骤失败重规划
//	reflexion     自评驱动：执行 → 评估 → 反思 → 带教训重试
//	router        分类驱动：先判意图，再路由到技能/成员，不做自由推理
//	self_ask      子问题驱动：拆子问题 → 逐个回答 → 汇总
//	function_call 工具驱动：无思考文本，一步选工具再作答
//	state_machine 状态驱动：固定状态流转，模型只做状态判断
//	orchestrator  协调器：总指挥派活给成员并汇总
//	hierarchical  分层：规划器拆子目标，成员各自细化执行
//	debate        辩论：正方生成 / 反方挑错，多轮后收敛
//	blackboard    黑板：成员围绕同一块共享状态板读写推进

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// hardDispatchErr 分发错误是否属于「必须停下」的状态。
// 审批挂起（本任务 / 子任务）不能折成观察文本喂回模型：模型会顺手换个
// 参数或换个工具重试，等于用一条没被批准的路把事做掉。
func hardDispatchErr(err error) bool {
	return errors.Is(err, ErrApprovalNeeded) || errors.Is(err, ErrChildApprovalPending)
}

// planStep 计划中的一步；Agent 为空表示由当前 Agent 自己执行
type planStep struct {
	Goal  string `json:"goal"`
	Agent string `json:"agent"`
	// DependsOn 依赖的步骤序号（1-based，指向 steps 数组下标+1）：
	// 空 = 依赖前一步（保守串行）；波次调度（O4）按依赖分层并发
	DependsOn []int `json:"depends_on,omitempty"`
}

// evalVerdict 反思型 Agent 的自评结果
type evalVerdict struct {
	Pass   bool   `json:"pass"`
	Score  int    `json:"score"`
	Issues string `json:"issues"`
}

// stateDecision 状态机的状态判断
type stateDecision struct {
	State string `json:"state"`
	Note  string `json:"note"`
	Final string `json:"final"`
}

// funcCallDecision 原生工具调用的一次决策
type funcCallDecision struct {
	Tool   string         `json:"tool"`
	Args   map[string]any `json:"args"`
	Answer string         `json:"answer"`
}

// routeDecision 路由决策
type routeDecision struct {
	Target string         `json:"target"`
	Args   map[string]any `json:"args"`
	Reason string         `json:"reason"`
}

// —— 通用小工具 ——

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// memberKeys 编排成员（去掉空值与自身，防止自调用）
func (u *UseCase) memberKeys(def *AgentDef) []string {
	out := make([]string, 0, len(def.Members))
	for _, m := range def.Members {
		m = strings.TrimSpace(m)
		if m == "" || m == def.AgentKey || containsStr(out, m) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// allowedSchemas 白名单内的能力（提示词与路由候选共用）
func (u *UseCase) allowedSchemas(ctx context.Context, def *AgentDef, caps []string) ([]CapabilitySchema, error) {
	all, err := u.catalog.Schemas(ctx)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]struct{}, len(caps))
	for _, c := range caps {
		allowed[c] = struct{}{}
	}
	out := make([]CapabilitySchema, 0, len(all))
	for _, s := range all {
		if _, ok := allowed[s.Name]; ok {
			out = append(out, s)
		}
	}
	return out, nil
}

func capabilityLines(schemas []CapabilitySchema) string {
	var b strings.Builder
	for _, s := range schemas {
		fmt.Fprintf(&b, "- %s（%s）：%s\n", s.Name, s.Type, truncateRunes(s.Description, 160))
	}
	return b.String()
}

// finish 记最终答案事件并返回结果
func (u *UseCase) finish(rec *Recorder, answer string) *RunResult {
	rec.event(EventFinal, rec.turn, map[string]any{"answer": answer})
	return &RunResult{Answer: answer, Turns: rec.turn}
}

// delegate 委派给成员 Agent 执行（复用任务链路，trace 里能看到父子任务）
func (u *UseCase) delegate(ctx context.Context, rec *Recorder, agentKey, input string) (string, error) {
	rec.turn++
	_, ans, err := u.runChildTask(ctx, rec.task, agentKey, input, rec)
	return ans, err
}

// —— 规划相关（plan_execute / orchestrator / hierarchical 共用）——

// —— 1. Plan-and-Execute ——

// —— 2. Reflexion ——

func evaluatorPrompt(def *AgentDef) string {
	return "你是严格的评审员，负责判断 Agent「" + def.Name + "」的答案是否真正完成了任务。\n" + `
只输出一个 JSON 对象：
{"pass": true/false, "score": 0-100, "issues": "不通过时列出具体问题（多条用；分隔），通过时留空"}

判定标准：
1. 是否回答了任务的全部要求，有没有漏项
2. 事实/计算/引用是否可靠，有没有编造
3. 是否只是复述过程而没给结论
4. 表述是否可直接交付给用户
分数 ≥80 且无重大问题时 pass=true；不要为了严格而挑刺，能交付就通过。`
}

func reflectorPrompt(def *AgentDef) string {
	return "你是 Agent「" + def.Name + "」的复盘教练。根据评估意见总结可执行的教训。\n" + `
直接输出教训文本（不要 JSON），要求：
1. 逐条对应评估指出的问题，说明「错在哪 → 下次怎么做」
2. 给出具体做法而不是"要更仔细"这类空话
3. 不超过 5 条`
}

func (u *UseCase) runReflexion(ctx context.Context, def *AgentDef, input string, rec *Recorder) (*RunResult, error) {
	system, err := u.buildSystemPrompt(ctx, def, effectiveCapabilities(rec.task, def))
	if err != nil {
		return nil, err
	}
	rounds := clampInt(u.turnBudget(def, 3), 1, 5)
	seed := "## 任务\n" + input + "\n\n## 执行记录\n"
	var draft string

	for round := 1; round <= rounds; round++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("执行被取消: %w", err)
		}
		rec.setProgress(10 + (round-1)*60/rounds)
		saved := rec.silentFinal
		rec.silentFinal = true // 草稿不是最终答案
		res, rerr := u.runToolLoop(ctx, def, system, seed, clampInt(u.turnBudget(def, 4), 2, 8), rec, nil)
		rec.silentFinal = saved
		if rerr != nil {
			return nil, fmt.Errorf("第 %d 轮执行失败: %w", round, rerr)
		}
		draft = res.Answer

		// 评估
		rec.turn++
		evalOut, cerr := u.chatWith(ctx, def, evaluatorPrompt(def), fmt.Sprintf("## 任务\n%s\n\n## 待评估答案\n%s", input, draft))
		if cerr != nil {
			return nil, fmt.Errorf("第 %d 轮评估失败: %w", round, cerr)
		}
		var ver evalVerdict
		if derr := decodeJSONInto(evalOut, &ver); derr != nil {
			ver.Pass = false
			ver.Score = 50
			ver.Issues = "评估输出不合规：" + truncateRunes(evalOut, 200)
		}
		rec.event(EventEvaluate, rec.turn, map[string]any{
			"round": round, "pass": ver.Pass, "score": ver.Score, "issues": truncateRunes(ver.Issues, 1000),
		})
		rec.setProgress(10 + round*60/rounds)
		if ver.Pass {
			return u.finish(rec, draft), nil
		}
		if round == rounds {
			break // 最后一轮不再反思，直接返回最好的一版
		}

		// 反思
		rec.turn++
		lesson, lerr := u.chatWith(ctx, def, reflectorPrompt(def),
			fmt.Sprintf("## 任务\n%s\n\n## 上一轮答案\n%s\n\n## 评估意见\n%s", input, draft, ver.Issues))
		if lerr != nil || strings.TrimSpace(lesson) == "" {
			lesson = ver.Issues
		}
		rec.event(EventReflect, rec.turn, map[string]any{"round": round, "lesson": truncateRunes(lesson, 1500)})
		seed = fmt.Sprintf("## 任务\n%s\n\n## 上一轮答案（未通过评估）\n%s\n\n## 反思教训（必须逐条修正）\n%s\n\n## 执行记录\n",
			input, draft, lesson)
	}
	return u.finish(rec, draft), nil
}

// —— 3. Router + Skill ——

// —— 4. Self-Ask ——

// —— 5. Function Call（原生单步工具调用）——

// —— 6. State Machine ——

// —— 7/8. Orchestrator / Hierarchical ——

// —— 9. Debate ——

// —— 10. Blackboard ——
