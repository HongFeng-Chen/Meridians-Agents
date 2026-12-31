package graphrag

import (
	"context"
	"fmt"
	"strings"
)

// Query 图谱问答：实体混合检索 -> 关系多跳扩展 -> 子图上下文 + 原文证据 -> LLM 生成
func (s *Service) Query(ctx context.Context, question string) (*GraphAnswer, error) {
	g, rels, empty, err := s.recall(ctx, question)
	if err != nil {
		return nil, err
	}
	if empty {
		return &GraphAnswer{Question: question, Answer: "知识图谱中未找到相关实体，无法回答。"}, nil
	}
	// 组装子图上下文并生成（无作用域：Query 由平台内部调用，不面向终端用户身份）
	return s.generate(ctx, question, g, rels, nil)
}

// Recall 图谱召回（只检索不生成）：实体混合检索 + 关系多跳扩展，返回子图。
// 供会话等场景把图谱上下文注入 LLM 提示词使用。
func (s *Service) Recall(ctx context.Context, question string) (*GraphAnswer, error) {
	g, rels, empty, err := s.recall(ctx, question)
	if err != nil {
		return nil, err
	}
	if empty {
		return &GraphAnswer{Question: question}, nil
	}
	ents := make([]Entity, 0, len(g.entities))
	for _, e := range g.entities {
		ents = append(ents, *e)
	}
	return &GraphAnswer{Question: question, Entities: ents, Relations: rels}, nil
}

// QueryScoped 按文档白名单隔离的图谱问答：召回后先裁剪到本人文档的实体/关系再生成。
// docIDs 为空表示该用户没有任何文档 → 直接返回"无相关实体"，不做跨用户召回。
func (s *Service) QueryScoped(ctx context.Context, question string, docIDs []string) (*GraphAnswer, error) {
	if len(docIDs) == 0 {
		return &GraphAnswer{Question: question, Answer: "你当前没有已入库的文档，无法回答。"}, nil
	}
	g, rels, empty, err := s.recall(ctx, question)
	if err != nil {
		return nil, err
	}
	if empty {
		return &GraphAnswer{Question: question, Answer: "知识图谱中未找到相关实体，无法回答。"}, nil
	}
	g, rels = scopeByDocs(g, rels, docIDs)
	if len(g.entities) == 0 {
		return &GraphAnswer{Question: question, Answer: "你的文档中未找到相关实体，无法回答。"}, nil
	}
	return s.generate(ctx, question, g, rels, docIDs)
}

// RecallScoped 按文档白名单隔离的图谱召回（只检索不生成）。
func (s *Service) RecallScoped(ctx context.Context, question string, docIDs []string) (*GraphAnswer, error) {
	if len(docIDs) == 0 {
		return &GraphAnswer{Question: question}, nil
	}
	g, rels, empty, err := s.recall(ctx, question)
	if err != nil {
		return nil, err
	}
	if empty {
		return &GraphAnswer{Question: question}, nil
	}
	g, rels = scopeByDocs(g, rels, docIDs)
	ents := make([]Entity, 0, len(g.entities))
	for _, e := range g.entities {
		ents = append(ents, *e)
	}
	return &GraphAnswer{Question: question, Entities: ents, Relations: rels}, nil
}

// scopeByDocs 按文档归属裁剪子图：实体/关系的 chunk_refs 形如 "doc_id#chunk_idx"。
//
// 两件事都必须做，少一件就等于没隔离：
//
//  1. 丢弃「没有任何自有引用」的实体/关系（fail closed，无归属节点不跨用户共享）；
//  2. **把保留下来的实体/关系里的 ChunkRefs 也裁掉别人的部分**。
//
// 只做第 1 步是这个模块此前的实现，也是这个漏洞的由来：实体 Milvus 同时被
// Alice 的 A-doc 和 Bob 的 B-doc 引用，Bob 查询时实体因 B-doc 被保留，
// 但 ChunkRefs 里仍留着 A-doc#0 —— 后续 resolveEvidence 会按它去读原文，
// 把 Alice 的文档内容拼进 Bob 的 Prompt。裁剪引用计数不解决这个问题，
// 泄漏的是原文。
//
// 关系还有额外一关：源/目标实体不在保留集合里就不保留关系，
// 否则会通过关系描述泄漏只属于他人文档的实体名。
func scopeByDocs(g *graph, rels []Relation, docIDs []string) (*graph, []Relation) {
	allowed := make(map[string]struct{}, len(docIDs))
	for _, id := range docIDs {
		allowed[id] = struct{}{}
	}
	// filterRefs 只保留自有文档的引用；顺序不变，便于证据按热度截断
	filterRefs := func(refs []string) []string {
		out := make([]string, 0, len(refs))
		for _, ref := range refs {
			i := strings.LastIndex(ref, "#")
			if i <= 0 {
				continue
			}
			if _, ok := allowed[ref[:i]]; ok {
				out = append(out, ref)
			}
		}
		return out
	}

	out := newGraph()
	for key, e := range g.entities {
		refs := filterRefs(e.ChunkRefs)
		if len(refs) == 0 {
			continue
		}
		cp := *e
		cp.ChunkRefs = refs
		out.entities[key] = &cp
	}

	kept := make([]Relation, 0, len(rels))
	for _, rel := range rels {
		refs := filterRefs(rel.ChunkRefs)
		if len(refs) == 0 {
			continue
		}
		// 两端实体都必须在保留集合内（否则关系本身就在描述别人的实体）
		if _, ok := out.entities[normName(rel.Source)]; !ok {
			continue
		}
		if _, ok := out.entities[normName(rel.Target)]; !ok {
			continue
		}
		cp := rel
		cp.ChunkRefs = refs
		kept = append(kept, cp)
	}
	return out, kept
}

// recall 召回公共步骤：返回子图、关系；empty 表示图中无相关实体
func (s *Service) recall(ctx context.Context, question string) (*graph, []Relation, bool, error) {
	qvec, err := s.embed.EmbedOne(ctx, question)
	if err != nil {
		return nil, nil, false, fmt.Errorf("embed question: %w", err)
	}

	// 1. 实体混合检索
	seeds, err := s.store.SearchEntities(ctx, question, qvec, s.opts.TopK)
	if err != nil {
		return nil, nil, false, err
	}
	// RRF 绝对分数线：低分种子整体不相关，不作为扩展起点（与 rag 问答管线同一刻度与阈值）。
	// 全滤空 = 本次召回整体不相关，返回 empty 由调用方兜底。
	if s.opts.MinScore > 0 {
		kept := make([]Entity, 0, len(seeds))
		for _, e := range seeds {
			if e.Score >= float32(s.opts.MinScore) {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			return nil, nil, true, nil
		}
		seeds = kept
	}
	if len(seeds) == 0 {
		return nil, nil, true, nil
	}

	// 2. 沿关系边扩展（最多 hops 跳）
	g := newGraph()
	seen := make(map[string]struct{})
	frontier := make([]string, 0, len(seeds))
	for _, e := range seeds {
		g.addEntity(e)
		seen[normName(e.Name)] = struct{}{}
		frontier = append(frontier, e.Name)
	}
	var allRels []Relation
	for hop := 0; hop < s.opts.Hops && len(frontier) > 0; hop++ {
		rels, err := s.store.RelationsOf(ctx, frontier, s.opts.MaxEdges)
		if err != nil {
			return nil, nil, false, err
		}
		next := make([]string, 0)
		for _, r := range rels {
			g.addRelation(r)
			for _, name := range []string{r.Source, r.Target} {
				key := normName(name)
				if _, ok := seen[key]; !ok {
					seen[key] = struct{}{}
					next = append(next, name)
				}
			}
		}
		allRels = append(allRels, rels...)
		frontier = next
	}

	// 3. 补全扩展出的节点描述
	discovered, err := s.store.EntitiesByNames(ctx, g.entityNames())
	if err != nil {
		return nil, nil, false, err
	}
	for _, e := range discovered {
		g.addEntity(e)
	}
	return g, allRels, false, nil
}
