package rag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go_agent/internal/pkg/identity"
	"go_agent/internal/pkg/principal"
	"strings"

	"github.com/go-kratos/kratos/v3/log"
)

// GetDoc 文档元数据（归属校验用；不存在返回 nil）
func (r *Rag) GetDoc(ctx context.Context, docID string) (*Document, error) {
	return r.repo.Get(ctx, docID)
}

// ListDocs 文档列表（MySQL 权威数据源）：按「系统 ∪ 本租户共享 ∪ 本人私有」可见性过滤，
// scopeFilter 非空时再按作用域收窄（前端「只看系统知识 / 只看我的」）。
func (r *Rag) ListDocs(ctx context.Context, scopeFilter string, limit int) ([]Document, error) {
	if limit <= 0 {
		limit = 200
	}
	return r.repo.List(ctx, identity.TenantID(ctx), identity.UserID(ctx), scopeFilter, limit)
}

// ListDocsInSpace 知识空间内文档清单（知识空间树按节点查看）。
// 管理权或可见权任一通过即可查看；空间体系未启用时报错。
func (r *Rag) ListDocsInSpace(ctx context.Context, spaceID string, limit int) ([]Document, error) {
	sid := strings.TrimSpace(spaceID)
	if sid == "" {
		return nil, fmt.Errorf("space_id 不能为空")
	}
	if err := r.checkSpaceReadable(ctx, sid); err != nil {
		return nil, err
	}
	return r.repo.ListBySpace(ctx, sid, limit)
}

// MoveDoc 把文档移动到目标知识空间（知识空间整理；Confluence 式页面移动）。
//
// 权限双闸：文档自身要可写（CanWriteDoc，防止搬走别人的东西），
// 目标空间要可管理（挂进去 = 空间成员可见，属于授权扩散动作）。
func (r *Rag) MoveDoc(ctx context.Context, docID, targetSpaceID string) (*Document, error) {
	docID = strings.TrimSpace(docID)
	target := strings.TrimSpace(targetSpaceID)
	if docID == "" || target == "" {
		return nil, fmt.Errorf("doc_id 与 space_id 均不能为空")
	}
	if r.spaceAccess == nil {
		return nil, fmt.Errorf("%w：空间体系未启用，不能移动文档", ErrScopeForbidden)
	}
	doc, err := r.repo.Get(ctx, docID)
	if err != nil {
		return nil, fmt.Errorf("读取文档归属: %w", err)
	}
	if doc == nil {
		return nil, fmt.Errorf("文档 %s 不存在", docID)
	}
	if !CanWriteDoc(ctx, doc) {
		return nil, fmt.Errorf("%w：%s 属于 %s 作用域，当前身份无权移动", ErrScopeForbidden, docID, scopeName(doc.Scope))
	}
	can, aerr := r.spaceAccess.CanManage(ctx, principal.From(ctx), target)
	if aerr != nil {
		return nil, fmt.Errorf("校验目标空间: %w", aerr)
	}
	if !can {
		return nil, fmt.Errorf("%w：对知识空间 %s 无管理权，不能把文档移进去", ErrScopeForbidden, target)
	}
	if doc.Scope == ScopeSystem && doc.SpaceID != target {
		// 系统知识挂进普通空间会让空间成员看到平台级知识，至少要求目标空间
		// 的管理权（上面已查）——这里只留提示，不做额外阻断。
		log.Warn("[rag] 系统知识被移动到自定义空间", "doc", docID, "space", target)
	}
	if err := r.repo.UpdateSpaceID(ctx, docID, target); err != nil {
		return nil, fmt.Errorf("更新文档空间: %w", err)
	}
	// 可见性变了，旧答案缓存全部失效
	_ = r.cache.Invalidate(ctx)
	doc.SpaceID = target
	return doc, nil
}

// DeleteDoc 删除文档：Milvus 分块 + 图谱引用摘除 + MySQL 元数据 + 缓存
//
// 归属校验放在这里而不是只放在 HTTP 层：任务 / Agent 工具等其他入口也走这个方法，
// 校验跟着用例走才不会被新入口绕过。规则按文档自身作用域判定（见 CanWriteDoc）。
func (r *Rag) DeleteDoc(ctx context.Context, docID string) (map[string]any, error) {
	if docID == "" {
		return nil, fmt.Errorf("doc_id 不能为空")
	}
	if doc, err := r.repo.Get(ctx, docID); err != nil {
		return nil, fmt.Errorf("读取文档归属: %w", err)
	} else if doc != nil && !CanWriteDoc(ctx, doc) {
		return nil, fmt.Errorf("%w：%s 属于 %s 作用域，当前身份无权删除", ErrScopeForbidden, docID, scopeName(doc.Scope))
	}
	nChunks, err := r.store.DeleteDoc(ctx, docID)
	if err != nil {
		return nil, fmt.Errorf("删除向量分块: %w", err)
	}
	nEnts, nRels, gerr := r.graph.DeleteDocGraph(ctx, docID)
	if e := r.repo.Delete(ctx, docID); e != nil {
		return nil, fmt.Errorf("删除文档元数据: %w", e)
	}
	_ = r.cache.Invalidate(ctx)

	resp := map[string]any{
		"doc_id":            docID,
		"deleted_chunks":    nChunks,
		"deleted_entities":  nEnts,
		"deleted_relations": nRels,
	}
	if gerr != nil {
		resp["graph_warning"] = gerr.Error()
	}
	return resp, nil
}

// Stats 系统概览（向量规模 + 文档数 + 图谱规模）
func (r *Rag) Stats(ctx context.Context) Stats {
	var st Stats
	if n, err := r.store.Count(ctx); err == nil {
		st.Chunks = n
	}
	if n, err := r.repo.Count(ctx); err == nil {
		st.Docs = n
	}
	if gs, err := r.graph.Stats(ctx); err == nil {
		st.Entities = gs.Entities
		st.Relations = gs.Relations
	}
	return st
}

// Info 运行参数（管理接口展示）
func (r *Rag) Info() map[string]any {
	return map[string]any{
		"embed_model": r.embed.Model(),
		"embed_dim":   r.embed.Dim(),
		"llm_model":   r.llm.Model(),
		"top_k":       r.topK,
		"top_n":       r.topN,
		"cache_ttl":   r.cacheTTL.String(),
		"graph_top_k": r.graphTop,
	}
}

// AnswerCacheKey 问答缓存键：问题 + 过滤条件的 sha256 前 12 字节。
//
// 键的语义属于领域（"什么算同一个问题"），所以由 biz 决定；data 层只负责存取，
// 批量失效时按前缀 SCAN（前缀登记在 internal/data/redis/models.AnswerPrefix）。
// 两侧前缀必须一致，契约由 internal/data/redis 的测试守着。
func AnswerCacheKey(question, filter string) string {
	sum := sha256.Sum256([]byte(question + "\x00" + filter))
	return "rag:ans:" + hex.EncodeToString(sum[:12])
}

// IngestLockKey 文档入库锁键（同一 doc_id 并发导入互斥）。
// 前缀同样登记在 internal/data/redis/models.IngestLockPrefix。
func IngestLockKey(docID string) string {
	return "rag:lock:ingest:" + docID
}
