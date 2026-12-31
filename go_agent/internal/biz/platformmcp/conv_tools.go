package platformmcp

import (
	"context"
	"fmt"
	"go_agent/internal/biz/conversation"
	"go_agent/internal/biz/history"
	"strings"
)

func (u *UseCase) listConversations(ctx context.Context, a args) (string, error) {
	f := conversation.Filter{
		Kw:     a.str("keyword"),
		Limit:  a.integer("limit", 20, 1, 200),
		Offset: a.integer("offset", 0, 0, 0),
	}
	convs, total, err := u.convs.List(ctx, f)
	if err != nil {
		return "", fmt.Errorf("查询会话列表失败: %w", err)
	}
	items := make([]map[string]any, 0, len(convs))
	for _, c := range convs {
		items = append(items, map[string]any{
			"conv_id":       c.ID,
			"title":         clip(c.Title, 120),
			"agent_key":     c.AgentKey,
			"message_count": c.MessageCount,
			"last_message":  clip(c.LastMessage, 200),
			"has_debate":    c.HasDebate,
			"created_at":    ts(c.CreatedAt),
			"updated_at":    ts(c.UpdatedAt),
		})
	}
	return encode(map[string]any{
		"total":         total,
		"count":         len(items),
		"conversations": items,
		"hint":          "用 get_conversation 看消息，get_conversation_trace 看该会话的工具调用与召回明细",
	})
}

func (u *UseCase) getConversation(ctx context.Context, a args) (string, error) {
	id := a.str("conv_id")
	if id == "" {
		return "", fmt.Errorf("conv_id 必填")
	}
	c, err := u.convs.Get(ctx, id)
	if err != nil {
		return "", fmt.Errorf("查询会话失败: %w", err)
	}
	limit := uint32(a.integer("limit", 20, 1, 100))
	before := int64(a.integer("before_id", 0, 0, 0))
	msgs, hasMore, err := u.convs.ListMessagesPage(ctx, id, limit, before)
	if err != nil {
		return "", fmt.Errorf("查询会话消息失败: %w", err)
	}
	items := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		item := map[string]any{
			"message_id": m.ID,
			"role":       m.Role,
			"speaker":    m.Speaker,
			"content":    clip(m.Content, 1500),
			"created_at": ts(m.CreatedAt),
		}
		if m.TaskID > 0 {
			item["task_id"] = m.TaskID
		}
		if strings.TrimSpace(m.Meta) != "" {
			item["meta"] = clip(m.Meta, 600)
		}
		items = append(items, item)
	}
	return encode(map[string]any{
		"conversation": map[string]any{
			"conv_id":       c.ID,
			"title":         c.Title,
			"agent_key":     c.AgentKey,
			"message_count": c.MessageCount,
			"created_at":    ts(c.CreatedAt),
			"updated_at":    ts(c.UpdatedAt),
		},
		"count":    len(items),
		"has_more": hasMore,
		"messages": items,
		"hint":     "还有更早消息时传 before_id=最早一条 message_id 继续翻页",
	})
}

func (u *UseCase) convTrace(ctx context.Context, a args) (string, error) {
	id := a.str("conv_id")
	if id == "" {
		return "", fmt.Errorf("conv_id 必填")
	}
	return u.queryHistories(ctx, a, id)
}

func (u *UseCase) listHistories(ctx context.Context, a args) (string, error) {
	return u.queryHistories(ctx, a, a.str("conv_id"))
}

func (u *UseCase) queryHistories(ctx context.Context, a args, convID string) (string, error) {
	f := history.Filter{
		Kind:   a.str("kind"),
		TaskID: uint64(a.integer("task_id", 0, 0, 0)),
		ConvID: convID,
		Ref:    a.str("ref"),
		Limit:  a.integer("limit", 50, 1, 200),
	}
	if v, ok := a["ok"]; ok {
		if b, isBool := v.(bool); isBool {
			f.OK = &b
		}
	}
	recs, total, err := u.hist.List(ctx, f)
	if err != nil {
		return "", fmt.Errorf("查询操作历史失败: %w", err)
	}
	items := make([]map[string]any, 0, len(recs))
	for _, r := range recs {
		item := map[string]any{
			"kind":       r.Kind,
			"ref":        r.Ref,
			"ok":         r.OK,
			"latency_ms": r.LatencyMS,
			"created_at": ts(r.CreatedAt),
		}
		if r.TaskID > 0 {
			item["task_id"] = r.TaskID
		}
		if r.ConvID != "" {
			item["conv_id"] = r.ConvID
		}
		if r.AgentKey != "" {
			item["agent_key"] = r.AgentKey
		}
		if q := clip(r.Query, 400); q != "" {
			item["query"] = q
		}
		if s := clip(r.Summary, 600); s != "" {
			item["summary"] = s
		}
		if d := clip(r.Detail, 800); d != "" {
			item["detail"] = d
		}
		items = append(items, item)
	}
	return encode(map[string]any{
		"total":   total,
		"count":   len(items),
		"records": items,
	})
}
