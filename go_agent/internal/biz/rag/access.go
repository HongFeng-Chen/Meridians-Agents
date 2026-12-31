package rag

import (
	"context"
	"fmt"
	"go_agent/internal/biz/history"
	"go_agent/internal/biz/rag/graphrag"
	"go_agent/internal/pkg/identity"
	"go_agent/internal/pkg/principal"
	"go_agent/internal/pkg/trace"
	"strconv"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// RetrieveForUser 按用户隔离的检索：只召回归属该用户文档的分块。
// 实现方式：MySQL 拿到该用户 doc_id 白名单 → 生成 Milvus 过滤表达式 doc_id in [...]。
// 用户没有文档时直接返回空，省掉一次 embedding 与向量检索。
func (r *Rag) RetrieveForUser(ctx context.Context, question, userID string) ([]Hit, error) {
	filter, empty, err := r.userDocFilter(ctx, userID)
	if err != nil {
		return nil, err
	}
	if empty {
		return nil, nil
	}
	return r.Retrieve(ctx, question, filter)
}

// userDocFilter 用户文档白名单过滤表达式；empty=true 表示该用户没有任何文档
func (r *Rag) userDocFilter(ctx context.Context, userID string) (filter string, empty bool, err error) {
	ids, err := r.visibleDocIDs(ctx, userID)
	if err != nil {
		return "", false, fmt.Errorf("查询用户文档: %w", err)
	}
	if len(ids) == 0 {
		return "", true, nil
	}
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = strconv.Quote(id)
	}
	return fmt.Sprintf("%s in [%s]", chunkDocIDField, strings.Join(quoted, ",")), false, nil
}

// GraphRecallForUser 按用户隔离的图谱召回：只保留引用了该用户文档的实体与关系。
func (r *Rag) GraphRecallForUser(ctx context.Context, question, userID string) (*graphrag.GraphAnswer, error) {
	ids, err := r.visibleDocIDs(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("查询用户文档: %w", err)
	}
	return r.graph.RecallScoped(ctx, question, ids)
}

// GraphQueryForUser 按用户隔离的图谱问答（生成式）。
func (r *Rag) GraphQueryForUser(ctx context.Context, question, userID string) (*graphrag.GraphAnswer, error) {
	ids, err := r.visibleDocIDs(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("查询用户文档: %w", err)
	}
	return r.graph.QueryScoped(ctx, question, ids)
}

// visibleDocIDs 当前身份可见的文档白名单（检索与图谱召回共用）。
//
// V2 空间授权优先：先由空间服务算出可见空间集合，再让仓储按 space_id 过滤；
// 空间服务不可用（未启用 / 查询失败）时退回 V1 三层作用域——检索可以少一点，
// 但不能因为空间服务抖动而变成「全部可见」。这个降级方向是刻意选的。
func (r *Rag) visibleDocIDs(ctx context.Context, userID string) ([]string, error) {
	tenantID := identity.TenantID(ctx)
	if r.spaces != nil {
		ids, err := r.spaces.AllowedSpaceIDs(ctx, principal.From(ctx))
		if err == nil && len(ids) > 0 {
			return r.repo.ListDocIDsBySpaces(ctx, tenantID, userID, ids)
		}
		if err != nil {
			log.Warn("[rag] 解析知识空间失败，退回三层作用域", "err", err)
		}
	}
	return r.repo.ListDocIDs(ctx, tenantID, userID)
}

// DocFilterForUser 用户文档白名单的 Milvus 过滤表达式；empty=true 表示该用户没有文档。
// 供问答接口在调用 Query（带 filter 的生成式检索）前复用同一份隔离条件。
func (r *Rag) DocFilterForUser(ctx context.Context, userID string) (string, bool, error) {
	return r.userDocFilter(ctx, userID)
}

// GraphQuery 图谱问答（带 Redis 缓存）。
// 每次召回异步落一条 GraphRAG 召回历史（op_histories），任务内调用自动关联 task。
func (r *Rag) GraphQuery(ctx context.Context, question string) (ans *graphrag.GraphAnswer, err error) {
	start := time.Now()
	// 图谱检索单独一类 span：它比向量检索贵一个数量级（多跳 + 证据回查），
	// 混在 rag.retrieve 里会让「图查询慢」和「向量召回慢」分不开。
	ctx, span := trace.Start(ctx, "graphrag.query",
		trace.String(trace.AttrKind, trace.KindGraphRAG))
	defer func() {
		if ans != nil {
			span.Set(trace.AttrGraphNodes, len(ans.Entities))
		}
		span.End(err)
	}()
	defer func() {
		if r.hist == nil {
			return
		}
		rec := &history.Record{
			Kind:      history.KindGraphRecall,
			Ref:       "graph",
			Query:     question,
			OK:        err == nil,
			LatencyMS: time.Since(start).Milliseconds(),
		}
		if err != nil {
			rec.Summary = err.Error()
		} else if ans != nil {
			rec.Summary = fmt.Sprintf("实体 %d / 关系 %d / 证据 %d", len(ans.Entities), len(ans.Relations), len(ans.Evidence))
			// 明细落库：命中实体 / 命中关系 / 检索子图证据 / 回答（详情弹层查看）
			rec.Detail = buildGraphDetail(ans)
		}
		r.hist.Record(ctx, rec)
	}()

	question = strings.TrimSpace(question)
	if question == "" {
		return nil, fmt.Errorf("问题为空")
	}
	key := AnswerCacheKey("graph|"+question, "")
	if cached, ok := r.cache.GetAnswer(ctx, key); ok {
		ans = &graphrag.GraphAnswer{
			Question: cached.Question, Answer: cached.Answer, Cached: true,
		}
		return ans, nil
	}
	ans, err = r.graph.Query(ctx, question)
	if err != nil {
		return nil, err
	}
	// 复用同一缓存通道：图谱答案不存引用，仅缓存文本
	r.cache.PutAnswer(ctx, key, &Answer{Question: ans.Question, Answer: ans.Answer}, r.cacheTTL)
	return ans, nil
}

// GraphStats 图谱规模
func (r *Rag) GraphStats(ctx context.Context) (graphrag.Stats, error) {
	return r.graph.Stats(ctx)
}

// GraphRecall 图谱召回（只检索不生成，无缓存）：实体混合检索 + 关系多跳扩展。
// 供会话场景把图谱上下文注入 LLM 提示词使用。
func (r *Rag) GraphRecall(ctx context.Context, question string) (*graphrag.GraphAnswer, error) {
	return r.graph.Recall(ctx, question)
}

// checkSpaceReadable 查看空间文档的准入：可见（AllowedSpaceIDs 命中）或可管理。
func (r *Rag) checkSpaceReadable(ctx context.Context, spaceID string) error {
	if r.spaceAccess == nil {
		return fmt.Errorf("%w：空间体系未启用", ErrScopeForbidden)
	}
	if can, err := r.spaceAccess.CanManage(ctx, principal.From(ctx), spaceID); err == nil && can {
		return nil
	}
	if r.spaces != nil {
		ids, err := r.spaces.AllowedSpaceIDs(ctx, principal.From(ctx))
		if err == nil {
			for _, id := range ids {
				if id == spaceID {
					return nil
				}
			}
			return fmt.Errorf("%w：知识空间 %s 不在你的可见范围内", ErrScopeForbidden, spaceID)
		}
	}
	return fmt.Errorf("%w：知识空间 %s 不可见", ErrScopeForbidden, spaceID)
}

// sameTenant 归属租户是否一致；历史数据（空租户）视为与默认租户同域，
// 避免升级后老文档突然「不属于任何人」而被拒绝覆盖
func sameTenant(docTenant, current string) bool {
	if docTenant == "" {
		docTenant = identity.DefaultTenant
	}
	if current == "" {
		current = identity.DefaultTenant
	}
	return docTenant == current
}
