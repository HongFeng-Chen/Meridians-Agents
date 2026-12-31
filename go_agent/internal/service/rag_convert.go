package service

// RAG / GraphRAG 领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运，业务规则留在 internal/biz/rag。

import (
	v1 "go_agent/api/rag/v1"
	"go_agent/internal/biz/rag"
	"go_agent/internal/biz/rag/graphrag"
)

func toIngestResult(res *rag.IngestResult) *v1.IngestResult {
	if res == nil {
		return &v1.IngestResult{}
	}
	return &v1.IngestResult{
		DocId:      res.DocID,
		Source:     res.Source,
		Mode:       res.Mode,
		Chars:      int32(res.Chars),
		Chunks:     int32(res.Chunks),
		Entities:   int32(res.Entities),
		Relations:  int32(res.Relations),
		Deduped:    res.Deduped,
		Purged:     int32(res.Purged),
		Duration:   int64(res.Duration),
		GraphError: res.GraphError,
	}
}

func toHit(h rag.Hit) *v1.Hit {
	return &v1.Hit{
		Id:       h.ID,
		DocId:    h.DocID,
		ChunkIdx: int32(h.ChunkIdx),
		Source:   h.Source,
		Text:     h.Text,
		Score:    h.Score,
	}
}

func toGraphAnswer(ans *graphrag.GraphAnswer) *v1.GraphAnswer {
	out := &v1.GraphAnswer{Evidence: ans.Evidence, Cached: ans.Cached, Answer: ans.Answer, Question: ans.Question}
	out.Entities = make([]*v1.Entity, 0, len(ans.Entities))
	for _, e := range ans.Entities {
		out.Entities = append(out.Entities, ToProtoEntity(e))
	}
	out.Relations = make([]*v1.Relation, 0, len(ans.Relations))
	for _, r := range ans.Relations {
		out.Relations = append(out.Relations, ToProtoRelation(r))
	}
	return out
}

// ToProtoEntity 图谱实体（RAG 与记忆共用）
func ToProtoEntity(e graphrag.Entity) *v1.Entity {
	return &v1.Entity{
		Name:        e.Name,
		Type:        e.Type,
		Description: e.Description,
		Freq:        int32(e.Freq),
		ChunkRefs:   e.ChunkRefs,
	}
}

// ToProtoRelation 图谱关系（RAG 与记忆共用）
func ToProtoRelation(r graphrag.Relation) *v1.Relation {
	return &v1.Relation{
		Source:      r.Source,
		Target:      r.Target,
		Relation:    r.Relation,
		Description: r.Description,
		Weight:      r.Weight,
		ChunkRefs:   r.ChunkRefs,
	}
}

// toDocument 文档元数据（rag.Document）→ 协议消息。
func toDocument(d *rag.Document) *v1.Document {
	if d == nil {
		return nil
	}
	return &v1.Document{
		DocId:     d.DocID,
		Source:    d.Source,
		Mode:      d.Mode,
		Status:    d.Status,
		Chars:     int32(d.Chars),
		Chunks:    int32(d.Chunks),
		Entities:  int32(d.Entities),
		Relations: int32(d.Relations),
		Checksum:  d.Checksum,
		CreatedAt: formatTime(d.CreatedAt),
		UpdatedAt: formatTime(d.UpdatedAt),
		Scope:     d.Scope,
		UserId:    d.UserID,
		TenantId:  d.TenantID,
		SpaceId:   d.SpaceID,
	}
}

// toRagInfo 把 biz 的运行参数 map 转成协议里的结构化快照。
// biz 层返回 map[string]any 是为了兼容历史管理接口，这里做一次显式收口，
// 避免把 map 直接透出到对外契约（gRPC 也需要强类型）。
func toRagInfo(m map[string]any) *v1.RagInfo {
	if m == nil {
		return nil
	}
	return &v1.RagInfo{
		EmbedModel: anyString(m["embed_model"]),
		EmbedDim:   int32(anyInt(m["embed_dim"])),
		LlmModel:   anyString(m["llm_model"]),
		TopK:       int32(anyInt(m["top_k"])),
		TopN:       int32(anyInt(m["top_n"])),
		CacheTtl:   anyString(m["cache_ttl"]),
		GraphTopK:  int32(anyInt(m["graph_top_k"])),
	}
}
