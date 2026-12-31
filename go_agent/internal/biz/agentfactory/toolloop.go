package agentfactory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go_agent/internal/pkg/budget"
	"strings"
	"unicode/utf8"
)

// runToolLoop 通用「LLM 输出协议 → 调能力 → 观察回填」循环：
// ReAct 与各架构模式的执行步骤都复用它，保证工具调用、错误自纠、轮数收敛行为一致。
// 工具循环的上下文管理参数：
//   - keepRecentTurns  最近 N 轮保留全文，更早的轮次压缩成一行摘要（滚动摘要，
//     把 O(n²) 的 transcript 重发压成近似线性）
//   - digestCap        观察摘要截断长度（摘要只保留「做了什么」而非全文）
//   - transcriptBudget 发送给 LLM 的 user 消息字符预算（rune 计），超过强制收敛
const (
	keepRecentTurns  = 3
	digestCap        = 160
	transcriptBudget = 120_000
)

func (u *UseCase) runToolLoop(ctx context.Context, def *AgentDef, system, seed string, maxTurns int, rec *Recorder, st *RunState) (*RunResult, error) {
	if maxTurns <= 0 {
		maxTurns = 8
	}
	if st == nil {
		st = &RunState{Seen: map[string]string{}, Approvals: map[string]ApprovalGrant{}}
	}
	rec.st = st
	// promptChars 每轮现算：与逐轮累加等价（累加的就是 system+seed+各段），
	// 且恢复（checkpoint 续跑）时无需重建累计值
	promptChars := func() int {
		n := utf8.RuneCountInString(system) + utf8.RuneCountInString(seed)
		for _, s := range st.Digest {
			n += utf8.RuneCountInString(s)
		}
		for _, s := range st.Recent {
			n += utf8.RuneCountInString(s)
		}
		return n
	}

	progressStep := 90 / maxTurns
	gated := gatedDef(def) // 开了人工审批的 Agent：每轮落 checkpoint，支持挂起后续跑

	call := func(user string) (string, error) {
		return u.chatWithOpts(ctx, def, system, user, 0.3, true)
	}

	for turn := st.LoopTurn + 1; turn <= maxTurns; turn++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("执行被取消: %w", err)
		}
		// 字符预算熔断：transcript 过长说明任务发散，强制收敛而不是继续烧 token
		if pc := promptChars(); pc > transcriptBudget {
			rec.event(EventError, rec.turn+1, map[string]any{"message": "上下文长度超预算，强制收敛"})
			break
		}
		rec.turn++
		st.LoopTurn = turn
		t := rec.turn
		rec.setProgress(5 + turn*progressStep)

		output, err := call(composeTranscript(seed, st.Digest, st.Recent))
		if err != nil {
			// 预算耗尽不是故障：把已有中间结论收敛成答案返回，任务算成功
			// （否则用户拿到的是一条「失败」，而钱已经花掉了）
			if errors.Is(err, budget.ErrExceeded) {
				snap := budget.From(ctx).Snapshot()
				rec.event(EventError, t, map[string]any{
					"message":         "token 预算耗尽，提前收敛",
					"budget_exceeded": true,
					"budget":          snap,
				})
				return &RunResult{Answer: convergeAnswer(st.Digest, st.Recent), Turns: turn, BudgetExceeded: true}, nil
			}
			return nil, fmt.Errorf("第 %d 轮 LLM 调用失败: %w", turn, err)
		}
		act, perr := parseLLMJSON(output)
		if perr != nil {
			// 模型输出不合规：喂回错误让它自纠，连续三次直接失败
			// （已开 JSON 模式，正常情况下极少触发；仅兜底老网关降级后的场景）
			rec.event(EventThought, t, map[string]any{"thought": truncateRunes(output, 500), "parse_error": perr.Error()})
			st.Recent = append(st.Recent, fmt.Sprintf("\n[第 %d 轮] 输出不合规：%v。请严格按输出协议重新输出 JSON。\n", turn, perr))
			st.InvalidCount++
			if st.InvalidCount >= 3 {
				return nil, fmt.Errorf("模型连续 %d 轮输出不合规，终止执行", st.InvalidCount)
			}
			continue
		}
		st.InvalidCount = 0
		if act.Thought != "" {
			rec.event(EventThought, t, map[string]any{"thought": act.Thought})
		}

		// 最终答案
		if strings.TrimSpace(act.Final) != "" {
			rec.event(EventFinal, t, map[string]any{"answer": act.Final})
			return &RunResult{Answer: act.Final, Turns: turn}, nil
		}

		// 行动
		name := strings.TrimSpace(act.Action.Name)
		if name == "" {
			st.Recent = append(st.Recent, "\n[本轮] 未指定 action.name，请输出 final 或合法 action。\n")
			continue
		}
		args := act.Action.Args
		if args == nil {
			args = map[string]any{}
		}
		rec.event(EventToolCall, t, map[string]any{"name": name, "args": args})

		// 人工审批闸门（O3 / P1-04）：统一在 InvokeDispatch 里判定（authorize 之后、
		// 执行之前），这里不再单独拦截——放在循环里会让 router / function_call
		// 这两条不经过 runToolLoop 的路径绕过闸门。
		section, aerr := u.performAction(ctx, rec, st, name, args, t)
		if aerr != nil {
			return nil, aerr
		}
		st.Recent = append(st.Recent, section)
		trimTranscript(st)
		// 开了审批闸门的 Agent：每轮边界落 checkpoint（挂起/崩溃都可从本轮之后恢复）
		if gated {
			rec.checkpoint(fmt.Sprintf(`{"kind":"loop","turn":%d}`, turn))
		}
	}

	// 轮数耗尽（或预算熔断）：强制让模型收敛一次
	return u.convergeLoop(rec, call, seed, st, maxTurns)
}

// performAction 执行一次能力调用并生成回填给模型的观察段。
// 同任务内去重：完全相同的能力 + 参数直接复用结果，提示模型别重复调用；
// 审批挂起属于硬状态，经 error 原样上抛（不能当观察结果喂回模型）。
func (u *UseCase) performAction(ctx context.Context, rec *Recorder, st *RunState, name string, args map[string]any, turn int) (string, error) {
	key := name + "|" + argsKey(args)
	if prevTurn, ok := st.Seen[key]; ok {
		rec.event(EventToolResult, turn, map[string]any{"name": name, "result": "(与先前轮次相同调用，已复用)", "is_error": false})
		return fmt.Sprintf("\n[第 %d 轮] 调用 %s\n观察: 与第 %s 轮的调用参数完全相同，结果不变。不要重复相同调用，请基于已有信息输出 final 或换参数。\n", turn, name, prevTurn), nil
	}
	observation, callErr := u.InvokeDispatch(ctx, name, args, rec)
	if callErr != nil {
		if errors.Is(callErr, ErrApprovalNeeded) || errors.Is(callErr, ErrChildApprovalPending) {
			// 审批挂起是硬状态：不能当观察结果喂回模型，原样上抛
			// （子任务挂起同理——父任务不能一边等审批一边"继续想办法"，
			// 那等于绕开审批拿别的路径把事做了）
			return "", callErr
		}
		observation = "[能力调用失败] " + callErr.Error()
	}
	rec.event(EventToolResult, turn, map[string]any{"name": name, "result": truncateRunes(observation, 4000), "is_error": callErr != nil})
	st.Seen[key] = fmt.Sprintf("第 %d 轮", turn)
	// 结构化标记包裹观察：模型定位信息更快，跨轮引用更准确
	return fmt.Sprintf("\n[第 %d 轮] 调用 %s\n<observation tool=%q turn=%d>\n%s\n</observation>\n", turn, name, name, turn, truncateRunes(observation, 4000)), nil
}

// trimTranscript 滚动摘要：只保留最近 keepRecentTurns 轮全文，更早的压成一行摘要。
func trimTranscript(st *RunState) {
	if len(st.Recent) > keepRecentTurns {
		st.Digest = append(st.Digest, summarizeSection(st.Recent[0]))
		st.Recent = st.Recent[1:]
	}
}

// convergeLoop 轮数耗尽（或预算熔断）：强制让模型收敛一次并取 final。
func (u *UseCase) convergeLoop(rec *Recorder, call func(string) (string, error), seed string, st *RunState, maxTurns int) (*RunResult, error) {
	rec.turn++
	t := rec.turn
	transcript := composeTranscript(seed, st.Digest, st.Recent) + "\n已达最大轮数，请立即基于以上信息输出 final。\n"
	output, err := call(transcript)
	if err != nil {
		return nil, fmt.Errorf("收敛轮 LLM 调用失败: %w", err)
	}
	if act, perr := parseLLMJSON(output); perr == nil && strings.TrimSpace(act.Final) != "" {
		rec.event(EventFinal, t, map[string]any{"answer": act.Final})
		return &RunResult{Answer: act.Final, Turns: maxTurns + 1}, nil
	}
	return nil, fmt.Errorf("执行 %d 轮后未得到最终答案", maxTurns)
}

// composeTranscript 组装 user 消息：任务种子 + 早期轮次摘要 + 最近轮次全文。
func composeTranscript(seed string, digest, recent []string) string {
	var b strings.Builder
	b.WriteString(seed)
	if len(digest) > 0 {
		b.WriteString("\n## 早期轮次摘要\n")
		for _, d := range digest {
			b.WriteString("- ")
			b.WriteString(d)
			b.WriteString("\n")
		}
		b.WriteString("\n## 最近执行记录\n")
	}
	for _, r := range recent {
		b.WriteString(r)
	}
	return b.String()
}

// summarizeSection 规则摘要（不再调 LLM——那会反过来烧 token）：
// 保留「第几轮调了什么」+ 观察开头一小段。
func summarizeSection(section string) string {
	s := strings.TrimSpace(section)
	if idx := strings.Index(s, "<observation"); idx >= 0 {
		head := strings.TrimSpace(s[:idx]) // [第 N 轮] 调用 X
		rest := strings.TrimSpace(s[idx:]) // <observation ...>...</observation>
		rest = strings.TrimPrefix(rest, "<observation")
		if close := strings.Index(rest, ">"); close >= 0 { // 吃掉属性段
			rest = strings.TrimSpace(rest[close+1:])
		}
		rest = strings.TrimSuffix(rest, "</observation>")
		return truncateRunes(head, 80) + " → " + truncateRunes(strings.TrimSpace(rest), digestCap)
	}
	return truncateRunes(s, digestCap)
}

// argsKey 能力调用去重键：能力名 + 参数 JSON（marshal 失败退化为 fmt）
func argsKey(args map[string]any) string {
	b, err := json.Marshal(args)
	if err != nil {
		return fmt.Sprint(args)
	}
	return string(b)
}
