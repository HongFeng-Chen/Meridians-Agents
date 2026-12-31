package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/biz/mcp"
	"go_agent/internal/biz/memory"
	"go_agent/internal/biz/rag/graphrag"
	"strings"
	"time"
)

// toolCatalog 可用 Agent 与 MCP 工具（best-effort）
func (u *UseCase) toolCatalog(ctx context.Context) ([]agentfactory.AgentDef, []mcp.Tool) {
	if u.deps == nil {
		return nil, nil
	}
	enabled := true
	if u.deps.Agents != nil {
		if defs, err := u.deps.Agents.ListDefs(ctx, agentfactory.DefFilter{Enabled: &enabled, Limit: chatToolLimit}); err == nil {
			return defs, nil
		}
	}
	if u.deps.MCP != nil {
		// OnlyAccessible：聊天能力目录只展示当前用户自己添加或被共享的 MCP 工具。
		if tools, err := u.deps.MCP.ListTools(ctx, mcp.ToolFilter{Enabled: &enabled, Limit: chatToolLimit, OnlyAccessible: true}); err == nil {
			return nil, tools
		}
	}
	return nil, nil
}

// execAction 执行一次工具调用（Agent 委派 / MCP 调用）。
// convID 写入任务的来源会话：任务链路（任务中心）与会话链路共用同一编号。
func (u *UseCase) execAction(ctx context.Context, convID string, act *chatAction) (observation, toolLabel string, err error) {
	typ := strings.ToLower(strings.TrimSpace(act.Action.Type))
	name := strings.TrimSpace(act.Action.Name)
	args := act.Action.Args
	if args == nil {
		args = map[string]any{}
	}
	switch typ {
	case "agent":
		if u.deps == nil || u.deps.Agents == nil {
			return "", "", fmt.Errorf("Agent 执行环境未配置")
		}
		input := agentInput(args)
		t, err := u.deps.Agents.SubmitTask(ctx, agentfactory.TaskInput{AgentKey: name, Input: input, ConvID: convID})
		if err != nil {
			return "", "agent:" + name, err
		}
		deadline := time.Now().Add(agentWaitTimeout)
		for {
			cur, err := u.deps.Agents.GetTask(ctx, t.ID)
			if err != nil {
				return "", "agent:" + name, err
			}
			switch cur.Status {
			case "succeeded":
				return cur.Result, fmt.Sprintf("agent:%s(#%d)", name, t.ID), nil
			case "failed", "canceled":
				return "", fmt.Sprintf("agent:%s(#%d)", name, t.ID), fmt.Errorf("任务 #%d %s: %s", t.ID, cur.Status, cur.ErrorMsg)
			}
			if time.Now().After(deadline) {
				return "", fmt.Sprintf("agent:%s(#%d)", name, t.ID), fmt.Errorf("任务 #%d 执行超时", t.ID)
			}
			select {
			case <-ctx.Done():
				return "", fmt.Sprintf("agent:%s(#%d)", name, t.ID), ctx.Err()
			case <-time.After(agentPollInterval):
			}
		}
	case "mcp":
		if u.deps == nil || u.deps.MCP == nil {
			return "", "", fmt.Errorf("MCP 执行环境未配置")
		}
		// 工具级审核设置：开启了人工审核的工具不允许会话 Agent 自动调用，
		// 避免「对话直连」成为绕过审批的后门。人工确认请走 MCP 工具页调用
		// 或由 Agent 任务触发审批（任务会挂起等待审核人批准后执行）。
		if t, terr := u.deps.MCP.ResolveTool(ctx, 0, name); terr == nil && t.RequireApproval {
			msg := fmt.Sprintf("工具 %s 已开启人工审核，会话 Agent 自动调用需先由人工确认，本次调用已阻止", name)
			if len(t.Approvers) > 0 {
				msg += "（审核人：" + strings.Join(t.Approvers, "、") + "）"
			}
			return "", "mcp:" + name, fmt.Errorf("%s", msg)
		}
		res, err := u.deps.MCP.CallTool(ctx, 0, name, args)
		if err != nil {
			return "", "mcp:" + name, err
		}
		text := res.Structured
		if text == "" {
			parts := make([]string, 0, len(res.Content))
			for _, c := range res.Content {
				if c.Text != "" {
					parts = append(parts, c.Text)
				} else {
					b, _ := json.Marshal(c)
					parts = append(parts, string(b))
				}
			}
			text = strings.Join(parts, "\n")
		}
		if res.IsError {
			return text, "mcp:" + name, fmt.Errorf("工具返回错误: %s", clipRunes(text, 200))
		}
		return text, "mcp:" + name, nil
	default:
		return "", "", fmt.Errorf("未知工具类型 %q（仅支持 agent / mcp）", act.Action.Type)
	}
}

// toolCatalogBlock 工具目录提示词块（Agent + MCP）
func (u *UseCase) toolCatalogBlock(agents []agentfactory.AgentDef, tools []mcp.Tool) string {
	var b strings.Builder
	if len(agents) > 0 {
		b.WriteString("### Agent（委派一个专责 Agent 执行任务，type=agent，name 填 agent_key）\n")
		for _, a := range agents {
			desc := clipRunes(a.Description, 120)
			if desc == "" {
				desc = clipRunes(a.System, 120)
			}
			fmt.Fprintf(&b, "- %s（%s）：%s\n", a.Name, a.AgentKey, desc)
		}
	}
	if len(tools) > 0 {
		b.WriteString("### MCP 工具（type=mcp，name 填 unique_name）\n")
		for _, t := range tools {
			fmt.Fprintf(&b, "- %s（%s）：%s\n", t.DisplayName, t.UniqueName, clipRunes(t.Description, 120))
		}
	}
	return strings.TrimSpace(b.String())
}

func (u *UseCase) chatSystem(toolBlock string, ctxBlocks []string) string {
	var b strings.Builder
	b.WriteString("你是智能平台的会话助手，与用户多轮对话。")
	b.WriteString("\n回答规则：\n")
	b.WriteString("1. 优先使用「已召回的上下文」回答；\n")
	b.WriteString("2. 上下文不足且可用工具能补齐时，调用工具获取；能直接回答就直接回答，不要为了调用而调用；\n")
	b.WriteString("3. 始终用中文回复。\n")
	if toolBlock != "" {
		b.WriteString("\n## 可用工具\n")
		b.WriteString(toolBlock)
		b.WriteString("\n调用协议：输出严格 JSON（不要输出其他文字）：\n")
		b.WriteString(`{"thought":"简短说明为什么调用","action":{"type":"agent或mcp","name":"工具名","args":{...}}}` + "\n")
		b.WriteString(`已有足够信息时输出：{"final":"给用户的最终回复"}` + "\n")
		b.WriteString("Agent 的 args 用 {\"input\":\"要委派的任务描述\"}；MCP 工具的 args 按其参数 schema 给出。\n")
	}
	if len(ctxBlocks) > 0 {
		b.WriteString("\n## 已召回的上下文（系统自动检索，可直接引用）\n")
		b.WriteString(strings.Join(ctxBlocks, "\n\n"))
		b.WriteString("\n")
	}
	return b.String()
}

// historyBlock 最近对话记录 + 本轮输入
func (u *UseCase) historyBlock(ctx context.Context, convID, content string) string {
	msgs, err := u.repo.ListMessages(ctx, convID)
	var b strings.Builder
	b.WriteString("## 对话记录（最近）\n")
	if err == nil {
		start := 0
		if len(msgs) > chatMaxHistory {
			start = len(msgs) - chatMaxHistory
		}
		for _, m := range msgs[start:] {
			role := "用户"
			if m.Role == RoleAssistant {
				role = "助手"
			}
			line := clipRunes(m.Content, chatHistoryClip)
			if tag := attachmentTag(m.Attachments); tag != "" {
				line = strings.TrimSpace(line + " " + tag)
			}
			fmt.Fprintf(&b, "%s：%s\n", role, line)
		}
	}
	return b.String()
}

func memoryLinesOf(mems []memory.RecalledMemory) []string {
	lines := make([]string, 0, len(mems))
	for _, m := range mems {
		if m.LongTermMemory == nil {
			continue
		}
		lines = append(lines, fmt.Sprintf("- [%.3f][%s] %s", m.Score, m.Kind, clipRunes(m.Content, 300)))
	}
	return lines
}

func graphLines(g *graphrag.GraphAnswer) []string {
	if g == nil || (len(g.Entities) == 0 && len(g.Relations) == 0) {
		return nil
	}
	lines := make([]string, 0, len(g.Entities)+len(g.Relations))
	for i, e := range g.Entities {
		if i >= 8 {
			break
		}
		desc := clipRunes(e.Description, 120)
		if desc != "" {
			desc = "：" + desc
		}
		lines = append(lines, fmt.Sprintf("- 实体 %s%s", e.Name, desc))
	}
	for i, r := range g.Relations {
		if i >= 12 {
			break
		}
		lines = append(lines, fmt.Sprintf("- %s -[%s]-> %s", r.Source, r.Relation, r.Target))
	}
	return lines
}

func agentInput(args map[string]any) string {
	if v, ok := args["input"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v, ok := args["task"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	b, _ := json.Marshal(args)
	return string(b)
}

func metaWithTurn(meta map[string]any, tools []string, turns int, failed bool, errMsg string) map[string]any {
	if len(tools) > 0 {
		meta["tools"] = tools
	}
	meta["turns"] = turns
	if failed {
		meta["ok"] = false
		meta["error"] = errMsg
	}
	return meta
}

func (u *UseCase) failAnswer(err error) string {
	return "本轮执行失败：" + err.Error()
}

func clipRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}
