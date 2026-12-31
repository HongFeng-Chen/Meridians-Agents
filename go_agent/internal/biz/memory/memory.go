package memory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"go_agent/internal/biz/history"
	"go_agent/internal/biz/rag"
	"go_agent/internal/biz/rag/graphrag"
	"go_agent/internal/conf"

	"github.com/go-kratos/kratos/v3/log"
)

// UseCase 记忆系统用例
type UseCase struct {
	repo       LongTermRepo
	short      ShortTermStore
	vec        VectorStore
	graph      GraphStore
	extractor  *graphrag.Extractor
	embed      rag.Embedder
	llm        rag.Chatter
	prompts    rag.Prompter
	shortTTL   time.Duration
	recallTopK int
	historyLim int
	graphOn    bool
	maxEnt     int
	maxRel     int
	// hist 统一操作历史（记忆召回记录，可为 nil：不记录）
	hist history.Recorder
	// conv 会话消息来源（可为 nil）：短期窗口为空时回源会话消息并反写 Redis
	conv ConversationSource
}

// New 创建记忆用例并确保向量集合存在（wire provider）
func New(
	repo LongTermRepo,
	short ShortTermStore,
	vec VectorStore,
	graph GraphStore,
	embed rag.Embedder,
	llm rag.Chatter,
	prompts rag.Prompter,
	hist history.Recorder,
	c *conf.Data,
) (*UseCase, error) {
	mc := c.GetMemory()
	shortTTL := mc.GetShortTTL().AsDuration()
	if shortTTL <= 0 {
		shortTTL = 24 * time.Hour
	}
	topK := int(mc.GetRecallTopK())
	if topK <= 0 {
		topK = 8
	}
	histLim := int(mc.GetHistoryLimit())
	if histLim <= 0 {
		histLim = 20
	}
	maxEnt := int(mc.GetGraphMaxEntities())
	if maxEnt <= 0 {
		maxEnt = 8
	}
	maxRel := int(mc.GetGraphMaxRelations())
	if maxRel <= 0 {
		maxRel = 6
	}
	graphOn := mc.GetGraphEnabled()

	u := &UseCase{
		repo:       repo,
		short:      short,
		vec:        vec,
		graph:      graph,
		embed:      embed,
		llm:        llm,
		prompts:    prompts,
		shortTTL:   shortTTL,
		recallTopK: topK,
		historyLim: histLim,
		graphOn:    graphOn,
		maxEnt:     maxEnt,
		maxRel:     maxRel,
		hist:       hist,
	}
	u.extractor = graphrag.NewExtractor(llm, prompts, maxEnt, maxRel)

	// 内置记忆规则种子（事实/画像/技能，幂等）
	seedBuiltinRules(context.Background(), repo)

	// 启动即确保记忆向量集合存在且已加载（残缺集合自愈补索引）
	readyCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := vec.EnsureCollection(readyCtx); err != nil {
		return nil, fmt.Errorf("初始化记忆向量集合: %w", err)
	}
	return u, nil
}

// normalize 补齐入参默认值
func normalize(in *RememberInput) error {
	in.Content = strings.TrimSpace(in.Content)
	if in.Content == "" {
		return fmt.Errorf("memory: content 不能为空")
	}
	if in.UserID == "" {
		in.UserID = "default"
	}
	if in.Kind == "" {
		in.Kind = KindFact
	}
	if in.TTL > 0 {
		t := time.Now().Add(in.TTL)
		in.ExpiresAt = &t
	}
	in.SessionID = strings.TrimSpace(in.SessionID)
	return nil
}

// checksumOf 内容指纹：同用户同内容视为同一条记忆
func checksumOf(userID, content string) string {
	sum := sha256.Sum256([]byte(userID + "\x00" + content))
	return hex.EncodeToString(sum[:])
}

// newID 生成记忆 ID（mem- + 16 位随机 hex）
func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "mem-" + hex.EncodeToString(b)
}

// Remember 写入长期记忆：MySQL 权威落库（含过期时间）-> Milvus 向量化（支持召回）
// -> GraphRAG 抽取实体关系入图谱（可关，失败降级为警告不阻断）。
func (u *UseCase) Remember(ctx context.Context, in RememberInput) (*RememberResult, error) {
	if err := normalize(&in); err != nil {
		return nil, err
	}
	sum := checksumOf(in.UserID, in.Content)

	// 内容级去重：同用户同内容直接复用已有记忆，不重复向量化/抽取
	if old, err := u.repo.FindByChecksum(ctx, in.UserID, sum); err == nil && old != nil && !old.ExpiredAt(time.Now()) {
		return &RememberResult{Memory: old, Deduped: true}, nil
	}

	m := &LongTermMemory{
		ID:         in.ID,
		UserID:     in.UserID,
		Kind:       in.Kind,
		Content:    in.Content,
		Importance: in.Importance,
		Tags:       in.Tags,
		Source:     in.Source,
		RuleName:   in.RuleName,
		SessionID:  in.SessionID,
		Checksum:   sum,
		ExpiresAt:  in.ExpiresAt,
	}
	if m.ID == "" {
		m.ID = newID()
	}

	// 1. 向量化入 Milvus（召回主通道，失败则整体失败）
	vec, err := u.embed.EmbedOne(ctx, in.Content)
	if err != nil {
		return nil, fmt.Errorf("memory: 向量化失败: %w", err)
	}
	if err := u.vec.Insert(ctx, m, vec); err != nil {
		return nil, fmt.Errorf("memory: 写入向量库失败: %w", err)
	}

	// 2. MySQL 权威落库
	if err := u.repo.Save(ctx, m); err != nil {
		return nil, fmt.Errorf("memory: 写入长期记忆失败: %w", err)
	}

	// 3. GraphRAG 图谱存储（best-effort：图谱失败不阻断记忆写入）
	useGraph := in.Graph == nil || *in.Graph
	res := &RememberResult{Memory: m}
	if useGraph && u.graphOn {
		ents, rels, gerr := u.ingestGraph(ctx, m)
		if gerr != nil {
			res.GraphWarning = gerr.Error()
			log.Warn("memory: 图谱抽取失败（记忆已入库）", "id", m.ID, "err", gerr)
		} else {
			res.Entities, res.Relations = ents, rels
			m.Entities, m.Relations = ents, rels
			_ = u.repo.Save(ctx, m) // 回填图谱统计
		}
	}
	return res, nil
}

// Recent 最近的长期记忆（不做语义检索，按写入时间新→旧）。
// 用途：新会话标题为空时，启动召回没有可用的 query，用最近沉淀兜底。
func (u *UseCase) Recent(ctx context.Context, userID string, limit int) ([]*LongTermMemory, error) {
	if userID == "" {
		userID = "default"
	}
	if limit <= 0 {
		limit = 5
	}
	mems, err := u.repo.List(ctx, userID, false, limit)
	if err != nil {
		return nil, fmt.Errorf("memory: 读取最近记忆失败: %w", err)
	}
	return mems, nil
}

// logRecall 落检索历史并回填命中记忆的召回统计（best-effort）
func (u *UseCase) logRecall(ctx context.Context, source, query, userID string, topK int, latencyMS int64, res *RecallResult) {
	if source == "" {
		source = RecallSourceAPI
	}
	ids := make([]string, 0, len(res.Memories))
	for _, m := range res.Memories {
		ids = append(ids, m.ID)
	}
	l := &RecallLog{
		UserID:    userID,
		Query:     clipText(query, 1000),
		Source:    source,
		TopK:      topK,
		Hits:      len(res.Memories),
		MemoryIDs: ids,
		LatencyMS: latencyMS,
		CreatedAt: time.Now(),
	}
	if err := u.repo.SaveRecallLog(ctx, l); err != nil {
		log.Warn("memory: 检索历史写入失败", "err", err)
	}
	if len(ids) > 0 {
		if err := u.repo.MarkRecalled(ctx, ids, time.Now()); err != nil {
			log.Warn("memory: 召回统计回填失败", "err", err)
		}
	}
}

// ---------- 短期记忆 ----------

// ---------- 会话消息回源 ----------

// ---------- 管理 ----------
