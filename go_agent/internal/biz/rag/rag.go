// Package rag 编排完整 RAG 流水线：
// 分块 -> 向量化 -> Milvus 入库 -> 元数据落 MySQL -> Redis 缓存问答结果。
package rag

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go_agent/internal/biz/history"
	"go_agent/internal/biz/rag/graphrag"
	"go_agent/internal/conf"
	"go_agent/internal/pkg/principal"
)

// IngestResult 入库结果
type IngestResult struct {
	DocID     string `json:"doc_id"`
	Source    string `json:"source"`
	Mode      string `json:"mode"`
	Chars     int    `json:"chars"`
	Chunks    int    `json:"chunks"`
	Entities  int    `json:"entities"`
	Relations int    `json:"relations"`
	Deduped   bool   `json:"deduped"` // 内容未变，跳过重复向量化
	// Purged 本次清理掉的旧版本行数（分块或图谱节点）：更新文档时写新版本
	// 之后再删旧版本，这个数不为 0 说明确实替换了一份旧内容
	Purged   int           `json:"purged"`
	Duration time.Duration `json:"duration"`
	// GraphError 非空 = 双索引部分成功：向量已就绪（Mode 已降级为 rag）、
	// 状态为 ready，仅图谱抽取失败；调用方可稍后用「补图谱」补齐
	GraphError string `json:"graph_error,omitempty"`
}

// Rag RAG 用例：混合检索问答 + GraphRAG 图谱问答
type Rag struct {
	store    ChunkStore
	graph    *graphrag.Service
	repo     DocumentRepo
	cache    AnswerCache
	locker   Locker
	embed    Embedder
	llm      Chatter
	prompts  Prompter
	chunker  *Chunker
	graphTop int
	// hist 统一操作历史（RAG / GraphRAG 召回记录，可为 nil：不记录）
	hist history.Recorder
	// spaces 知识空间解析（V2）。nil 时退化为 V1 三层作用域。
	spaces SpaceScope
	// spaceAccess 空间管理权校验（同实现对象的空间接口视图，nil 表示不支持自定义空间入库）
	spaceAccess SpaceAccess

	topK       int
	topN       int
	cacheTTL   time.Duration
	embedBatch int
	// minRRF RRF 绝对分数线：低于此值的召回直接剔除（无保底）。
	minRRF float64
	// 问答前置开关：范围判定 / 查询改写 / LLM 轻量预审（任一 LLM 失败均降级不阻断）
	scopeCheck bool
	rewrite    bool
	prescreen  bool
	// rerankMin 交叉编码器相关性下限（0~1）：rerank 成功后低于此值的候选剔除
	rerankMin float64
	// rerank 召回精排（可选：conf.Data.rerank 未启用时为 nil，按检索原序返回）
	rerank *Reranker
}

// SpaceScope 知识空间解析（由 biz/space 实现；nil 表示未启用空间体系）。
//
// 只依赖窄接口：RAG 不需要知道空间树怎么建，只需要「这个人能看见哪些空间」。
type SpaceScope interface {
	AllowedSpaceIDs(ctx context.Context, p *principal.Principal) ([]string, error)
}

// SpaceAccess 目标空间的管理权校验（biz/space 实现）。
//
// 文档挂到自定义空间 = 让空间成员可见，属于管理动作；
// 用窄接口而不是直接依赖 space.UseCase，测试 fake 不必实现全量方法。
type SpaceAccess interface {
	CanManage(ctx context.Context, p *principal.Principal, spaceID string) (bool, error)
}

// NewRag 构建 RAG 用例（wire provider）
func NewRag(
	store ChunkStore,
	graphStore graphrag.Store,
	repo DocumentRepo,
	cache AnswerCache,
	locker Locker,
	embed Embedder,
	llm Chatter,
	prompts Prompter,
	hist history.Recorder,
	spaces SpaceScope,
	c *conf.Data,
) (*Rag, error) {
	rc := c.GetRag()
	topK := int(rc.GetTopK())
	if topK <= 0 {
		topK = 10
	}
	topN := int(rc.GetTopN())
	if topN <= 0 {
		topN = 5
	}
	maxChunk := int(rc.GetMaxChunk())
	if maxChunk <= 0 {
		maxChunk = 600
	}
	overlap := int(rc.GetOverlap())
	if overlap <= 0 {
		overlap = 100
	}
	batch := int(rc.GetEmbedBatch())
	if batch <= 0 {
		batch = 32
	}
	minRRF := rc.GetMinRRF()
	if minRRF <= 0 {
		minRRF = DefaultMinRRF
	}
	rerankMin := c.GetRerank().GetMinScore()
	if rerankMin <= 0 {
		rerankMin = DefaultRerankMin
	}
	ttl := rc.GetCacheTTL().AsDuration()
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}

	ch := New(maxChunk, overlap)
	r := &Rag{
		store:      store,
		repo:       repo,
		cache:      cache,
		locker:     locker,
		embed:      embed,
		llm:        llm,
		prompts:    prompts,
		chunker:    ch,
		graphTop:   int(rc.GetGraphTopK()),
		hist:       hist,
		spaces:     spaces,
		topK:       topK,
		topN:       topN,
		cacheTTL:   ttl,
		embedBatch: batch,
		minRRF:     minRRF,
		scopeCheck: rc.GetScopeCheck(),
		rewrite:    rc.GetRewrite(),
		prescreen:  rc.GetPrescreen(),
		rerankMin:  rerankMin,
		rerank:     NewReranker(c),
	}
	// 同一个实现对象再取一份「管理权校验」的窄接口视图；实现不含该能力时为 nil
	if sa, ok := spaces.(SpaceAccess); ok {
		r.spaceAccess = sa
	}

	// 启动即确保主集合存在且已加载（残缺集合会自动补索引）
	readyCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := store.EnsureCollection(readyCtx); err != nil {
		return nil, fmt.Errorf("初始化向量集合: %w", err)
	}

	// GraphRAG 复用同一 Milvus 连接、Embedding 与 LLM，仅需注入图集合与取证回调
	gs, err := graphrag.New(context.Background(), graphrag.Deps{
		Store:    graphStore,
		Embedder: embed,
		LLM:      llm,
		Prompts:  prompts,
		Evidence: &evidenceAdapter{store: store},
		Splitter: ch,
		Options: graphrag.Options{
			TopK:         int(rc.GetGraphTopK()),
			Hops:         int(rc.GetGraphHops()),
			MaxEdges:     int(rc.GetGraphMaxEdges()),
			MaxEntities:  int(rc.GetGraphMaxEntities()),
			MaxRelations: int(rc.GetGraphMaxRelations()),
			MinScore:     minRRF, // 种子实体同一 RRF 绝对线，GraphRAG 与 RAG 同理过滤
		},
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 GraphRAG: %w", err)
	}
	r.graph = gs
	return r, nil
}

// EnsureReady 启动期检查向量集合（不存在则创建，残缺则补索引）
func (r *Rag) EnsureReady(ctx context.Context) error {
	return r.store.EnsureCollection(ctx)
}

// 索引模式：同一份文档可以只建一种索引，也可以两种同建。
//
// 这是「实时库」的核心：一个库、一份文档，检索侧再按需选 RAG 还是 GraphRAG，
// 不再要求用户把同一篇文档导两遍（导两遍会互相清理，见 IngestDocument 的模式切换）。
const (
	// ModeVector 向量 + BM25 混合检索（原文级召回，秒级入库）
	ModeVector = "rag"
	// ModeGraph 实体关系图谱（跨片段、多跳推理，入库需多次调用 LLM）
	ModeGraph = "graph"
	// ModeBoth 双索引：向量与图谱各写一份，两种检索都能命中
	ModeBoth = "both"
)

// NormalizeMode 归一化索引模式：空值默认向量索引；非法值直接报错，
// 避免拼错的 mode 静默落成 rag——用户以为建了图谱，实际只有向量。
func NormalizeMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", ModeVector:
		return ModeVector, nil
	case ModeGraph:
		return ModeGraph, nil
	case ModeBoth:
		return ModeBoth, nil
	}
	return "", fmt.Errorf("索引模式 %q 不支持：可选 rag（向量）/ graph（图谱）/ both（双索引）", mode)
}
