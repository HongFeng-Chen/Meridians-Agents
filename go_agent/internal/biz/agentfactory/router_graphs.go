package agentfactory

import (
	"context"
	"fmt"
	"strings"
)

func routerPrompt(def *AgentDef, schemas []CapabilitySchema) string {
	var b strings.Builder
	b.WriteString("你是 Agent「")
	b.WriteString(def.Name)
	b.WriteString("」的路由器。你的唯一职责是判断这个任务该交给哪个技能处理，不要自己推理任务内容。\n\n## 可路由技能\n")
	b.WriteString(capabilityLines(schemas))
	b.WriteString(`
只输出一个 JSON 对象：
{"target": "技能名或 none", "args": {}, "reason": "一句话说明为什么路由到它"}

规则：
1. 只有确实能推进任务时才选技能；纯问答、闲聊、写作类任务输出 "none"
2. args 必须符合该技能的参数示例
3. 一次只选一个技能，不做多步规划
4. 不确定就选 none，由本 Agent 直接回答`)
	return b.String()
}

func directSystem(def *AgentDef) string {
	sys := "你是 Agent「" + def.Name + "」。"
	if def.Description != "" {
		sys += def.Description
	}
	if def.System != "" {
		sys += "\n\n" + def.System
	}
	return sys + "\n\n直接输出面向用户的答案，不要输出 JSON。"
}

func (u *UseCase) runRouter(ctx context.Context, def *AgentDef, input string, rec *Recorder) (*RunResult, error) {
	schemas, err := u.allowedSchemas(ctx, def, effectiveCapabilities(rec.task, def))
	if err != nil {
		return nil, err
	}
	// 没有可路由的技能：退化为直答，避免空转
	if len(schemas) == 0 {
		return u.runSimple(ctx, def, input, rec)
	}

	rec.turn++
	out, err := u.chatWith(ctx, def, routerPrompt(def, schemas), input)
	if err != nil {
		return nil, fmt.Errorf("路由判断失败: %w", err)
	}
	var route routeDecision
	if derr := decodeJSONInto(out, &route); derr != nil {
		return nil, fmt.Errorf("路由输出不合规: %w", derr)
	}
	target := strings.TrimSpace(route.Target)
	rec.event(EventRoute, rec.turn, map[string]any{
		"target": target, "args": route.Args, "reason": truncateRunes(route.Reason, 500),
	})

	if target == "" || strings.EqualFold(target, "none") || strings.EqualFold(target, "direct") {
		rec.setProgress(60)
		rec.turn++
		answer, aerr := u.chatWith(ctx, def, directSystem(def), input)
		if aerr != nil {
			return nil, aerr
		}
		return u.finish(rec, answer), nil
	}

	args := route.Args
	if args == nil {
		args = map[string]any{}
	}
	rec.event(EventToolCall, rec.turn, map[string]any{"name": target, "args": args})
	obs, callErr := u.InvokeDispatch(ctx, target, args, rec)
	if callErr != nil {
		if hardDispatchErr(callErr) {
			return nil, callErr
		}
		obs = "[路由技能调用失败] " + callErr.Error()
	}
	rec.event(EventToolResult, rec.turn, map[string]any{"name": target, "result": truncateRunes(obs, 4000), "is_error": callErr != nil})

	rec.setProgress(80)
	rec.turn++
	system := directSystem(def) + "\n\n下面给你该技能返回的结果，请据此直接回答用户任务；结果失败要如实说明，不要编造。"
	answer, aerr := u.chatWith(ctx, def, system,
		fmt.Sprintf("## 任务\n%s\n\n## 技能 %s 的结果\n%s", input, target, truncateRunes(obs, 6000)))
	if aerr != nil {
		return nil, aerr
	}
	return u.finish(rec, answer), nil
}

func decomposePrompt(def *AgentDef) string {
	return "你是 Agent「" + def.Name + "」的提问拆解器。把任务拆成 1~4 个必须回答的子问题，用于逐个求解后再回答原问题。\n" + `
只输出一个 JSON 对象：
{"questions":["子问题1","子问题2"]}

要求：
1. 子问题要能被独立回答，且合起来足以回答原问题
2. 简单任务只给 1 个（甚至 0 个）子问题，不要为了拆而拆
3. 不要包含"如何回答原问题"这类元问题`
}

func (u *UseCase) runSelfAsk(ctx context.Context, def *AgentDef, input string, rec *Recorder) (*RunResult, error) {
	rec.turn++
	out, err := u.chatWith(ctx, def, decomposePrompt(def), "## 任务\n"+input)
	if err != nil {
		return nil, fmt.Errorf("子问题拆解失败: %w", err)
	}
	var qd struct {
		Questions []string `json:"questions"`
	}
	if derr := decodeJSONInto(out, &qd); derr != nil {
		return nil, fmt.Errorf("子问题解析失败: %w", derr)
	}
	questions := make([]string, 0, 4)
	for _, q := range qd.Questions {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		questions = append(questions, q)
		if len(questions) >= 4 {
			break
		}
	}
	if len(questions) == 0 {
		return u.runSimple(ctx, def, input, rec)
	}
	rec.event(EventPlan, rec.turn, map[string]any{"questions": questions})

	system, err := u.buildSystemPrompt(ctx, def, effectiveCapabilities(rec.task, def))
	if err != nil {
		return nil, err
	}
	qa := make([]string, 0, len(questions))
	for i, q := range questions {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("执行被取消: %w", err)
		}
		rec.setProgress(10 + i*70/len(questions))
		saved := rec.silentFinal
		rec.silentFinal = true // 子答案不是最终答案
		res, rerr := u.runToolLoop(ctx, def, system, "## 子问题\n"+q+"\n\n## 执行记录\n", clampInt(u.turnBudget(def, 3), 2, 6), rec, nil)
		rec.silentFinal = saved
		if rerr != nil {
			qa = append(qa, fmt.Sprintf("Q%d：%s\nA：（未能回答：%v）", i+1, q, rerr))
			continue
		}
		rec.event(EventNode, rec.turn, map[string]any{
			"node": fmt.Sprintf("q%d", i+1), "kind": "subq", "status": "done", "output": truncateRunes(res.Answer, 800),
		})
		qa = append(qa, fmt.Sprintf("Q%d：%s\nA：%s", i+1, q, res.Answer))
	}

	rec.setProgress(88)
	rec.turn++
	system2 := directSystem(def) + "\n\n下面是你自己拆出的子问题与答案，请综合它们回答原问题。"
	answer, aerr := u.chatWith(ctx, def, system2,
		fmt.Sprintf("## 原问题\n%s\n\n## 子问题与答案\n%s", input, strings.Join(qa, "\n\n")))
	if aerr != nil {
		return nil, aerr
	}
	return u.finish(rec, answer), nil
}

func funcCallPrompt(def *AgentDef, schemas []CapabilitySchema) string {
	var b strings.Builder
	if def.System != "" {
		b.WriteString(def.System)
		b.WriteString("\n\n")
	}
	b.WriteString("## 可用工具\n")
	b.WriteString(capabilityLines(schemas))
	b.WriteString(`
## 输出协议
只输出一个 JSON 对象，不要写思考过程、不要输出解释文字：

需要工具时：
{"tool":"工具名","args":{}}

可以直接回答时：
{"answer":"面向用户的完整答案"}

规则：
1. 只调用一次工具，拿到结果后会再给你一次机会作答
2. args 必须是对象，符合工具参数示例
3. 不写 thought，不写分析，不输出 JSON 以外的内容`)
	return b.String()
}

func (u *UseCase) runFunctionCall(ctx context.Context, def *AgentDef, input string, rec *Recorder) (*RunResult, error) {
	schemas, err := u.allowedSchemas(ctx, def, effectiveCapabilities(rec.task, def))
	if err != nil {
		return nil, err
	}
	if len(schemas) == 0 {
		return u.runSimple(ctx, def, input, rec)
	}

	rec.turn++
	out, err := u.chatWith(ctx, def, funcCallPrompt(def, schemas), input)
	if err != nil {
		return nil, fmt.Errorf("工具选择失败: %w", err)
	}
	var fc funcCallDecision
	if derr := decodeJSONInto(out, &fc); derr != nil {
		// 模型没按协议、但给了自然语言答案：容忍
		if strings.TrimSpace(out) != "" {
			return u.finish(rec, strings.TrimSpace(out)), nil
		}
		return nil, fmt.Errorf("工具调用输出不合规: %w", derr)
	}
	tool := strings.TrimSpace(fc.Tool)
	if tool == "" || strings.EqualFold(tool, "none") {
		answer := strings.TrimSpace(fc.Answer)
		if answer == "" {
			answer = strings.TrimSpace(out)
		}
		return u.finish(rec, answer), nil
	}

	args := fc.Args
	if args == nil {
		args = map[string]any{}
	}
	rec.event(EventToolCall, rec.turn, map[string]any{"name": tool, "args": args})
	obs, callErr := u.InvokeDispatch(ctx, tool, args, rec)
	if callErr != nil {
		if hardDispatchErr(callErr) {
			return nil, callErr
		}
		obs = "[工具调用失败] " + callErr.Error()
	}
	rec.event(EventToolResult, rec.turn, map[string]any{"name": tool, "result": truncateRunes(obs, 4000), "is_error": callErr != nil})

	rec.setProgress(80)
	rec.turn++
	system := directSystem(def) + "\n\n根据工具结果作答，只输出最终答案文本。"
	answer, aerr := u.chatWith(ctx, def, system,
		fmt.Sprintf("## 任务\n%s\n\n## 工具 %s 的结果\n%s", input, tool, truncateRunes(obs, 6000)))
	if aerr != nil {
		return nil, aerr
	}
	return u.finish(rec, answer), nil
}
