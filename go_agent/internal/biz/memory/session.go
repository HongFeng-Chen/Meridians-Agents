package memory

import (
	"context"
	"fmt"
	"go_agent/internal/biz/prompt"
	"go_agent/internal/pkg/identity"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// Answer 基于记忆回答：短期历史 + 长期召回（向量+图谱）组装上下文 -> LLM 生成，
// 并把本轮问答写回短期记忆（续期）。
func (u *UseCase) Answer(ctx context.Context, sessionID, userID, question string) (*MemoryAnswer, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return nil, fmt.Errorf("memory: 问题为空")
	}
	if userID == "" {
		userID = "default"
	}

	// 1. 短期历史 + 长期召回
	history, _ := u.short.History(ctx, sessionID, u.historyLim)
	recall, err := u.Recall(ctx, question, userID, 0, true, RecallSourceAnswer)
	if err != nil {
		return nil, err
	}

	// 2. 组装上下文
	systemPrompt := u.render(ctx, prompt.KeyMemorySystem, nil)
	userPrompt := u.render(ctx, prompt.KeyMemoryUser, map[string]string{
		"history":  renderHistory(history),
		"context":  renderRecall(recall),
		"question": question,
	})

	// 3. LLM 生成
	ans, err := u.llm.Chat(ctx, systemPrompt, userPrompt)
	if err != nil {
		return nil, fmt.Errorf("memory: 生成回答失败: %w", err)
	}

	// 4. 本轮问答写回短期记忆（写入续期）
	now := time.Now()
	_ = u.short.Append(ctx, sessionID, Message{Role: "user", Content: question, At: now}, u.shortTTL)
	_ = u.short.Append(ctx, sessionID, Message{Role: "assistant", Content: ans, At: now}, u.shortTTL)

	return &MemoryAnswer{SessionID: sessionID, Question: question, Answer: ans, Recall: recall}, nil
}

// AppendMessage 追加一条会话消息到短期记忆（写入续期）
func (u *UseCase) AppendMessage(ctx context.Context, sessionID, role, content string) error {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(content) == "" {
		return fmt.Errorf("memory: session_id 与 content 不能为空")
	}
	if role == "" {
		role = "user"
	}
	return u.short.Append(ctx, sessionID, Message{Role: role, Content: content, At: time.Now()}, u.shortTTL)
}

// History 会话最近消息（按时间正序）：
// 先读 Redis 短期窗口；为空且注入了会话消息来源时，回源 MySQL 会话消息
// （同 session_id = 会话 ID）并反写 Redis（带 TTL 续期），保证有内容可查。
func (u *UseCase) History(ctx context.Context, sessionID string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = u.historyLim
	}
	msgs, err := u.short.History(ctx, sessionID, limit)
	if err != nil || len(msgs) > 0 || u.conv == nil {
		return msgs, err
	}
	// Redis 无数据：从会话消息表回源最近 limit 条
	// 带上当前身份：会话历史是用户数据，按会话 ID 直接取等于「知道 ID 就能读」，
	// 归属过滤必须落到 SQL 条件上（repo 层校验 conversation.user_id）
	src, serr := u.conv.ListRecent(ctx, sessionID, identity.UserID(ctx), limit)
	if serr != nil || len(src) == 0 {
		return msgs, err
	}
	for _, m := range src {
		_ = u.short.Append(ctx, sessionID, Message{Role: m.Role, Content: m.Content, At: m.At}, u.shortTTL)
	}
	return u.short.History(ctx, sessionID, limit)
}

// ClearSession 清空会话短期记忆
func (u *UseCase) ClearSession(ctx context.Context, sessionID string) error {
	return u.short.Clear(ctx, sessionID)
}

// ShortMessage 会话消息回源结构（来自 conversation 消息表的最小投影）
type ShortMessage struct {
	Role    string
	Content string
	At      time.Time
}

// ConversationSource 会话消息来源（由 data 层适配 conversation 仓库提供）。
// 可为 nil：未注入时短期窗口为空就是空，不回源。
type ConversationSource interface {
	// ListRecent 取会话最近 limit 条消息（按时间正序返回）。
	// userID 非空时只返回归属该用户的会话消息（不匹配则返回空）。
	ListRecent(ctx context.Context, conversationID, userID string, limit int) ([]ShortMessage, error)
}

// SetConversationSource 注入会话消息来源（wire 装配后调用；仅启动期使用，无并发）。
func (u *UseCase) SetConversationSource(src ConversationSource) {
	u.conv = src
}

// SessionLen 会话消息数
func (u *UseCase) SessionLen(ctx context.Context, sessionID string) (int64, error) {
	return u.short.Len(ctx, sessionID)
}

// Get 长期记忆详情（向量 + MySQL）
func (u *UseCase) Get(ctx context.Context, id string) (*LongTermMemory, error) {
	m, err := u.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, ErrNotFound
	}
	m.Expired = m.ExpiredAt(time.Now())
	return m, nil
}

// List 记忆列表；includeExpired=false 时过滤已过期
func (u *UseCase) List(ctx context.Context, userID string, includeExpired bool, limit int) ([]*LongTermMemory, error) {
	if limit <= 0 {
		limit = 100
	}
	mems, err := u.repo.List(ctx, userID, includeExpired, limit)
	if err != nil {
		return nil, err
	}
	if !includeExpired {
		now := time.Now()
		out := mems[:0]
		for _, m := range mems {
			if !m.ExpiredAt(now) {
				out = append(out, m)
			}
		}
		mems = out
	}
	return mems, nil
}

// Delete 删除长期记忆：MySQL + 向量 + 图谱孤儿节点
func (u *UseCase) Delete(ctx context.Context, id string) (*RememberResult, error) {
	m, err := u.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// 返回被删除的记录本身（含创建时间等），便于调用方做审计/撤销提示
	res := &RememberResult{Memory: m}
	if n, err := u.vec.DeleteByMemory(ctx, id); err != nil {
		log.Warn("memory: 删除向量失败", "id", id, "err", err)
	} else {
		_ = n
	}
	if ents, rels, err := u.graph.DetachDocRefs(ctx, memoryRefDocPrefix(m.UserID, id)); err != nil {
		res.GraphWarning = err.Error()
	} else {
		res.Entities, res.Relations = ents, rels
	}
	if err := u.repo.Delete(ctx, id); err != nil {
		return nil, fmt.Errorf("memory: 删除记录失败: %w", err)
	}
	return res, nil
}

// PurgeExpired 清理全部已过期记忆（MySQL + 向量 + 图谱），返回清理条数
func (u *UseCase) PurgeExpired(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 500
	}
	expired, err := u.repo.ListExpired(ctx, limit)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, m := range expired {
		_, _ = u.vec.DeleteByMemory(ctx, m.ID)
		if _, _, gerr := u.graph.DetachDocRefs(ctx, memoryRefDocPrefix(m.UserID, m.ID)); gerr != nil {
			log.Warn("memory: 移除记忆图谱引用失败", "id", m.ID, "err", gerr)
		}
		if err := u.repo.Delete(ctx, m.ID); err != nil {
			return n, fmt.Errorf("memory: 清理 %s 失败: %w", m.ID, err)
		}
		n++
	}
	return n, nil
}

// Stats 记忆规模概览
func (u *UseCase) Stats(ctx context.Context) (map[string]any, error) {
	total, expired, err := u.repo.Count(ctx)
	if err != nil {
		return nil, err
	}
	vecN, _ := u.vec.Count(ctx)
	out := map[string]any{
		"memories_total":   total,
		"memories_expired": expired,
		"vector_entities":  vecN,
	}
	if ents, rels, err := u.graph.Counts(ctx); err == nil {
		out["graph_entities"] = ents
		out["graph_relations"] = rels
	}
	return out, nil
}

// Info 运行参数
func (u *UseCase) Info() map[string]any {
	return map[string]any{
		"embed_model":  u.embed.Model(),
		"embed_dim":    u.embed.Dim(),
		"short_ttl":    u.shortTTL.String(),
		"recall_top_k": u.recallTopK,
		"history_lim":  u.historyLim,
		"graph_on":     u.graphOn,
	}
}
