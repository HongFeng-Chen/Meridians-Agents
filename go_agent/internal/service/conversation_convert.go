package service

// 会话领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运，归属校验等业务规则留在 conversation_service.go。

import (
	v1 "go_agent/api/conversation/v1"
	"go_agent/internal/biz/conversation"
)

func toConversation(c conversation.Conversation) *v1.Conversation {
	return &v1.Conversation{
		Id:           c.ID,
		Title:        c.Title,
		AgentKey:     c.AgentKey,
		LlmSource:    c.LLMSource,
		MessageCount: c.MessageCount,
		LastMessage:  c.LastMessage,
		CreatedAt:    formatTime(c.CreatedAt),
		UpdatedAt:    formatTime(c.UpdatedAt),
		HasDebate:    c.HasDebate,
		UserId:       c.UserID,
	}
}

func toMessage(m conversation.Message) *v1.ConversationMessage {
	out := &v1.ConversationMessage{
		Id:             m.ID,
		ConversationId: m.ConversationID,
		Role:           m.Role,
		Content:        m.Content,
		Meta:           m.Meta,
		TaskId:         m.TaskID,
		CreatedAt:      formatTime(m.CreatedAt),
		Speaker:        m.Speaker,
	}
	for _, a := range m.Attachments {
		out.Attachments = append(out.Attachments, toAttachment(a))
	}
	return out
}

func toAttachment(a conversation.Attachment) *v1.Attachment {
	return &v1.Attachment{Name: a.Name, Url: a.URL, Mime: a.MIME, Size: a.Size}
}

func fromAttachment(a *v1.Attachment) conversation.Attachment {
	return conversation.Attachment{Name: a.GetName(), URL: a.GetUrl(), MIME: a.GetMime(), Size: a.GetSize()}
}

func fromAttachments(list []*v1.Attachment) []conversation.Attachment {
	if len(list) == 0 {
		return nil
	}
	out := make([]conversation.Attachment, 0, len(list))
	for _, a := range list {
		out = append(out, fromAttachment(a))
	}
	return out
}

// toSessionBootstrap 启动召回 DO → DTO（nil 时不返回该字段）
func toSessionBootstrap(b *conversation.SessionBootstrap) *v1.SessionBootstrap {
	if b == nil {
		return nil
	}
	out := &v1.SessionBootstrap{
		ContextBlock: b.Block,
		Source:       b.Source,
		Skipped:      b.Skipped,
		Error:        b.Err,
		Memories:     make([]*v1.SessionBootstrapMemory, 0, len(b.Memories)),
	}
	for _, m := range b.Memories {
		if m.LongTermMemory == nil {
			continue
		}
		out.Memories = append(out.Memories, &v1.SessionBootstrapMemory{
			Id:         m.ID,
			Kind:       m.Kind,
			Content:    m.Content,
			Score:      float64(m.Score),
			Importance: int32(m.Importance),
			Source:     m.Source,
			SessionId:  m.SessionID,
		})
	}
	return out
}

func toDebateRole(r *v1.DebateRole) conversation.DebateRole {
	return conversation.DebateRole{Name: r.GetName(), Persona: r.GetPersona(), Stance: r.GetStance(), Style: r.GetStyle()}
}

func toProtoDebate(d *conversation.Debate) *v1.Debate {
	if d == nil {
		return nil
	}
	roles := make([]*v1.DebateRole, 0, len(d.Roles))
	for _, r := range d.Roles {
		roles = append(roles, &v1.DebateRole{Name: r.Name, Persona: r.Persona, Stance: r.Stance, Style: r.Style})
	}
	out := &v1.Debate{
		Id:             d.ID,
		ConversationId: d.ConversationID,
		Topic:          d.Topic,
		Status:         d.Status,
		Round:          int32(d.Round),
		MaxRounds:      int32(d.MaxRounds),
		EndRule:        d.EndRule,
		Roles:          roles,
		CreatedAt:      formatTime(d.CreatedAt),
		UpdatedAt:      formatTime(d.UpdatedAt),
	}
	if d.FinishedAt != nil {
		out.FinishedAt = formatTime(*d.FinishedAt)
	}
	return out
}
