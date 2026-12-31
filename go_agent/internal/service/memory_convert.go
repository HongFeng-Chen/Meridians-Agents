package service

// 记忆领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运，业务规则留在 internal/biz/memory。

import (
	v1 "go_agent/api/memory/v1"
	ragv1 "go_agent/api/rag/v1"
	"go_agent/internal/biz/memory"
	"time"
)

func toLongTerm(m *memory.LongTermMemory) *v1.LongTermMemory {
	if m == nil {
		return nil
	}
	out := &v1.LongTermMemory{
		Id:          m.ID,
		UserId:      m.UserID,
		Kind:        m.Kind,
		Content:     m.Content,
		Importance:  int32(m.Importance),
		Tags:        m.Tags,
		Source:      m.Source,
		RuleName:    m.RuleName,
		SessionId:   m.SessionID,
		Entities:    int32(m.Entities),
		Relations:   int32(m.Relations),
		RecallCount: int32(m.RecallCount),
		CreatedAt:   m.CreatedAt.Format(time.RFC3339),
		UpdatedAt:   m.UpdatedAt.Format(time.RFC3339),
		Deduped:     m.Deduped,
		Expired:     m.Expired,
	}
	if m.ExpiresAt != nil {
		s := m.ExpiresAt.Format(time.RFC3339)
		out.ExpiresAt = &s
	}
	if m.LastRecalledAt != nil {
		s := m.LastRecalledAt.Format(time.RFC3339)
		out.LastRecalledAt = &s
	}
	return out
}

func toRecalled(r memory.RecalledMemory) *v1.RecalledMemory {
	base := toLongTerm(r.LongTermMemory)
	return &v1.RecalledMemory{
		Id:             base.GetId(),
		UserId:         base.GetUserId(),
		Kind:           base.GetKind(),
		Content:        base.GetContent(),
		Importance:     base.GetImportance(),
		Tags:           base.GetTags(),
		Source:         base.GetSource(),
		RuleName:       base.GetRuleName(),
		SessionId:      base.GetSessionId(),
		Entities:       base.GetEntities(),
		Relations:      base.GetRelations(),
		RecallCount:    base.GetRecallCount(),
		LastRecalledAt: base.LastRecalledAt,
		ExpiresAt:      base.ExpiresAt,
		CreatedAt:      base.GetCreatedAt(),
		UpdatedAt:      base.GetUpdatedAt(),
		Deduped:        base.GetDeduped(),
		Expired:        base.GetExpired(),
		Score:          r.Score,
	}
}

func toRecallResult(res *memory.RecallResult) *v1.RecallResult {
	if res == nil {
		return nil
	}
	out := &v1.RecallResult{
		Query:    res.Query,
		UserId:   res.UserID,
		Memories: make([]*v1.RecalledMemory, 0, len(res.Memories)),
	}
	for _, m := range res.Memories {
		out.Memories = append(out.Memories, toRecalled(m))
	}
	if res.Graph != nil {
		out.Graph = &v1.GraphContext{
			Entities:  make([]*ragv1.Entity, 0, len(res.Graph.Entities)),
			Relations: make([]*ragv1.Relation, 0, len(res.Graph.Relations)),
		}
		for _, e := range res.Graph.Entities {
			out.Graph.Entities = append(out.Graph.Entities, ToProtoEntity(e))
		}
		for _, r := range res.Graph.Relations {
			out.Graph.Relations = append(out.Graph.Relations, ToProtoRelation(r))
		}
	}
	return out
}

func toRememberResult(res *memory.RememberResult) *v1.RememberResult {
	if res == nil {
		return &v1.RememberResult{}
	}
	return &v1.RememberResult{
		Memory:       toLongTerm(res.Memory),
		Deduped:      res.Deduped,
		Entities:     int32(res.Entities),
		Relations:    int32(res.Relations),
		GraphWarning: res.GraphWarning,
	}
}

func toRule(r *memory.MemoryRule) *v1.MemoryRule {
	if r == nil {
		return nil
	}
	return &v1.MemoryRule{
		Id:          r.ID,
		Name:        r.Name,
		Type:        r.Type,
		Kind:        r.Kind,
		Instruction: r.Instruction,
		Builtin:     r.Builtin,
		Enabled:     r.Enabled,
		CreatedAt:   r.CreatedAt.Format(time.RFC3339),
		UpdatedAt:   r.UpdatedAt.Format(time.RFC3339),
	}
}

func toExtracted(m memory.ExtractedMemory) *v1.ExtractedMemory {
	return &v1.ExtractedMemory{
		Content:    m.Content,
		Kind:       m.Kind,
		Importance: int32(m.Importance),
		Tags:       m.Tags,
		Deduped:    m.Deduped,
		MemoryId:   m.MemoryID,
		RuleId:     m.RuleID,
		RuleName:   m.RuleName,
		Error:      m.Error,
	}
}
