package memory

import (
	"context"
	"fmt"
	"go_agent/internal/biz/history"
	"go_agent/internal/biz/rag/graphrag"
	"sort"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// ingestGraph 记忆内容 -> 实体/关系抽取 -> 与库中已有实体合并 -> 向量化入图集合。
// 记忆是短文本（单块），引用为 "mem::<user>::<memoryID>#0"，删除时按此前缀清理孤儿节点。
//
// 合并只发生在**同一个用户**的既有实体之间：图谱集合与 RAG 文档共用，
// 跨用户合并会把 A 的描述、频率、引用并进 B 也能搜到的节点（见 graph_scope.go）。
func (u *UseCase) ingestGraph(ctx context.Context, m *LongTermMemory) (int, int, error) {
	ex, err := u.extractor.Extract(ctx, m.Content)
	if err != nil {
		return 0, 0, fmt.Errorf("抽取实体关系: %w", err)
	}
	ref := memoryRef(m.UserID, m.ID)

	// 与库中已有实体合并（同用户跨记忆去重，频率累加）
	names := make([]string, 0, len(ex.Entities))
	for _, e := range ex.Entities {
		names = append(names, e.Name)
	}
	existing, err := u.graph.ExistingEntities(ctx, names)
	if err != nil {
		return 0, 0, fmt.Errorf("查询已有实体: %w", err)
	}
	ents := make([]graphrag.Entity, 0, len(ex.Entities))
	entMap := make(map[string]graphrag.Entity, len(ex.Entities))
	for _, e := range ex.Entities {
		if old, ok := existing[normName(e.Name)]; ok && refsOwnedBy(old.ChunkRefs, m.UserID) {
			owned := pruneRefs(old.ChunkRefs, m.UserID)
			// 频率只累计本人记忆出现次数：old.Freq 含他人贡献，直接用会泄漏他人规模
			e.Freq = 1 + len(owned)
			if len(old.Description) > len(e.Description) {
				e.Description = old.Description
			}
			e.ChunkRefs = mergeRefs([]string{ref}, owned)
		} else {
			// 他人实体（或全新）：独立成节点，不继承任何描述/频率/引用
			e.Freq = 1
			e.ChunkRefs = []string{ref}
		}
		ents = append(ents, e)
		entMap[normName(e.Name)] = e
	}

	// 关系只保留两端都在实体集内的边
	rels := make([]graphrag.Relation, 0, len(ex.Relations))
	for _, r := range ex.Relations {
		if _, ok := entMap[normName(r.Source)]; !ok {
			continue
		}
		if _, ok := entMap[normName(r.Target)]; !ok {
			continue
		}
		r.Weight = 1
		r.ChunkRefs = []string{ref}
		rels = append(rels, r)
	}

	if len(ents) > 0 {
		contents := make([]string, len(ents))
		for i, e := range ents {
			contents[i] = entityContent(e)
		}
		vecs, err := u.embed.Embed(ctx, contents)
		if err != nil {
			return 0, 0, fmt.Errorf("向量化实体: %w", err)
		}
		if err := u.graph.InsertEntities(ctx, ents, contents, vecs); err != nil {
			return 0, 0, fmt.Errorf("写入实体: %w", err)
		}
	}
	if len(rels) > 0 {
		descs := make([]string, len(rels))
		for i, r := range rels {
			descs[i] = relationContent(r)
		}
		vecs, err := u.embed.Embed(ctx, descs)
		if err != nil {
			return 0, 0, fmt.Errorf("向量化关系: %w", err)
		}
		if err := u.graph.InsertRelations(ctx, rels, vecs); err != nil {
			return 0, 0, fmt.Errorf("写入关系: %w", err)
		}
	}
	return len(ents), len(rels), nil
}

// Recall 长期记忆召回：Milvus 混合检索（BM25+Dense）+ 过滤已过期
// + 可选图谱多跳上下文（与文档图谱共享节点，能召回跨记忆的关联）。
// 每次召回异步落一条记忆召回历史（op_histories），任务内调用自动关联 task。
func (u *UseCase) Recall(ctx context.Context, query, userID string, topK int, withGraph bool, source string) (res *RecallResult, err error) {
	start := time.Now()
	defer func() {
		u.observeRecall(ctx, start, query, userID, topK, withGraph, source, res, err)
	}()

	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("memory: 查询为空")
	}
	if topK <= 0 {
		topK = u.recallTopK
	}
	if userID == "" {
		userID = "default"
	}
	res = &RecallResult{Query: query, UserID: userID}

	qvec, err := u.embed.EmbedOne(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("memory: 向量化查询失败: %w", err)
	}

	// 1. 向量召回 + 补全 MySQL 权威记录 + 过滤过期
	res.Memories, err = u.recallVectors(ctx, query, qvec, userID, topK)
	if err != nil {
		return nil, err
	}

	// 2. 图谱召回（可选）
	if withGraph && u.graph != nil {
		res.Graph = u.recallGraph(ctx, query, qvec, userID)
	}
	return res, nil
}

// observeRecall 召回观测：落检索历史并回填召回统计，失败不阻断召回主流程。
func (u *UseCase) observeRecall(ctx context.Context, start time.Time, query, userID string, topK int, withGraph bool, source string, res *RecallResult, err error) {
	latency := time.Since(start).Milliseconds()
	if u.hist == nil {
		return
	}
	rec := &history.Record{
		Kind:      history.KindMemoryRecall,
		Ref:       "vector",
		Query:     query + "@" + userID,
		OK:        err == nil,
		LatencyMS: latency,
	}
	if withGraph && u.graph != nil {
		rec.Ref = "vector+graph"
	}
	if err != nil {
		rec.Summary = err.Error()
	} else if res != nil {
		summary := fmt.Sprintf("命中 %d 条记忆", len(res.Memories))
		if res.Graph != nil {
			summary += fmt.Sprintf("，图谱 %d 实体 / %d 关系", len(res.Graph.Entities), len(res.Graph.Relations))
		}
		rec.Summary = summary
		rec.Detail = buildRecallDetail(res, withGraph)
	}
	u.hist.Record(ctx, rec)

	// 检索历史 + 召回统计回填（失败不阻断召回主流程）
	if err == nil && res != nil {
		u.logRecall(ctx, source, query, userID, topK, latency, res)
	}
}

// recallVectors 向量召回 → 补全 MySQL 权威记录 → 过滤已删 / 已过期。
// 向量残留但 MySQL 已删或已过期的命中直接跳过。
func (u *UseCase) recallVectors(ctx context.Context, query string, qvec []float32, userID string, topK int) ([]RecalledMemory, error) {
	hits, err := u.vec.Search(ctx, query, qvec, topK, userID)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return nil, nil
	}
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
	}
	mems, err := u.repo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("memory: 读取记忆详情: %w", err)
	}
	byID := make(map[string]*LongTermMemory, len(mems))
	for _, m := range mems {
		byID[m.ID] = m
	}
	var out []RecalledMemory
	now := time.Now()
	for _, h := range hits {
		m, ok := byID[h.ID]
		if !ok || m.ExpiredAt(now) {
			continue
		}
		out = append(out, RecalledMemory{LongTermMemory: m, Score: h.Score})
	}
	return out, nil
}

// recallGraph 图谱召回：实体混合检索 -> 关系多跳扩展 -> 子图。
//
// 图谱与 RAG 文档共用，检索本身没有用户维度，所以召回结果必须在这里
// 按引用归属裁剪：只留含本人引用的实体/关系，并裁掉其中的他人引用
// （与 graphrag.scopeByDocs 同一套口径，见 graph_scope.go）。
func (u *UseCase) recallGraph(ctx context.Context, query string, qvec []float32, userID string) *GraphContext {
	rawSeeds, err := u.graph.SearchEntities(ctx, query, qvec, 6)
	seeds := make([]graphrag.Entity, 0, len(rawSeeds))
	for _, e := range rawSeeds {
		if !refsOwnedBy(e.ChunkRefs, userID) {
			continue // 只有他人引用：不属于本次召回范围
		}
		cp := e
		cp.ChunkRefs = pruneRefs(e.ChunkRefs, userID)
		seeds = append(seeds, cp)
	}
	if err != nil {
		log.Warn("memory: 图谱实体检索失败（跳过图谱召回）", "err", err)
		return nil
	}
	if len(seeds) == 0 {
		return nil
	}

	gc := &GraphContext{Entities: seeds}
	seen := make(map[string]string, len(seeds)) // normKey -> 原始名
	seenRels := make(map[string]struct{})
	frontier := make([]string, 0, len(seeds))
	for _, e := range seeds {
		seen[normName(e.Name)] = e.Name
		frontier = append(frontier, e.Name)
	}
	for hop := 0; hop < 2 && len(frontier) > 0; hop++ {
		rels, err := u.graph.RelationsOf(ctx, frontier, 50)
		if err != nil {
			break
		}
		frontier = frontier[:0]
		for _, r := range rels {
			if !refsOwnedBy(r.ChunkRefs, userID) {
				continue // 他人记忆里抽出的关系，不参与本人的图谱上下文
			}
			relKey := normName(r.Source) + "|" + normName(r.Target) + "|" + normName(r.Relation)
			if _, dup := seenRels[relKey]; dup {
				continue
			}
			seenRels[relKey] = struct{}{}
			r.ChunkRefs = pruneRefs(r.ChunkRefs, userID)
			gc.Relations = append(gc.Relations, r)
			for _, name := range []string{r.Source, r.Target} {
				if _, ok := seen[normName(name)]; !ok {
					seen[normName(name)] = name
					frontier = append(frontier, name)
				}
			}
		}
	}
	if extras := extraNames(seen, seeds); len(extras) > 0 {
		if more, err := u.graph.EntitiesByNames(ctx, extras); err == nil {
			for _, e := range more {
				if !refsOwnedBy(e.ChunkRefs, userID) {
					continue // 扩展出来的邻居可能只属于他人
				}
				cp := e
				cp.ChunkRefs = pruneRefs(e.ChunkRefs, userID)
				gc.Entities = append(gc.Entities, cp)
			}
		}
	}
	sort.SliceStable(gc.Relations, func(i, j int) bool { return gc.Relations[i].Weight > gc.Relations[j].Weight })
	if len(gc.Relations) > 20 {
		gc.Relations = gc.Relations[:20]
	}
	return gc
}

// extraNames 返回 seen 中不属于种子实体的原始名（多跳扩展发现的新节点）
func extraNames(seen map[string]string, seeds []graphrag.Entity) []string {
	seedKeys := make(map[string]struct{}, len(seeds))
	for _, e := range seeds {
		seedKeys[normName(e.Name)] = struct{}{}
	}
	out := make([]string, 0, len(seen)-len(seedKeys))
	for _, orig := range seen {
		if _, ok := seedKeys[normName(orig)]; !ok {
			out = append(out, orig)
		}
	}
	return out
}
