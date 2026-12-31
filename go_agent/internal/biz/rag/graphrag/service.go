// service.go GraphRAG 业务编排：图谱构建（摄取）与图谱问答。
package graphrag

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// Service GraphRAG 服务
type Service struct {
	extractor *Extractor
	embed     Embedder
	llm       Chatter
	prompts   Prompter
	store     Store
	evidence  Evidence
	splitter  Splitter
	opts      Options
}

// Deps 构造依赖
type Deps struct {
	Store    Store
	Embedder Embedder
	LLM      Chatter
	Prompts  Prompter
	Evidence Evidence
	Splitter Splitter
	Options  Options
}

// New 创建 GraphRAG 服务并确保图集合存在
func New(ctx context.Context, d Deps) (*Service, error) {
	if d.Options.TopK <= 0 {
		d.Options.TopK = 8
	}
	if d.Options.Hops <= 0 {
		d.Options.Hops = 2
	}
	if d.Options.MaxEdges <= 0 {
		d.Options.MaxEdges = 200
	}
	if d.Options.MaxEntities <= 0 {
		d.Options.MaxEntities = 10
	}
	if d.Options.MaxRelations <= 0 {
		d.Options.MaxRelations = 8
	}
	if err := d.Store.EnsureCollections(ctx); err != nil {
		return nil, err
	}
	return &Service{
		extractor: NewExtractor(d.LLM, d.Prompts, d.Options.MaxEntities, d.Options.MaxRelations),
		embed:     d.Embedder,
		llm:       d.LLM,
		prompts:   d.Prompts,
		store:     d.Store,
		evidence:  d.Evidence,
		splitter:  d.Splitter,
		opts:      d.Options,
	}, nil
}

// graph 查询期内存子图（实体按 name 归一化去重合并）
type graph struct {
	entities  map[string]*Entity
	relations []Relation
}

func newGraph() *graph {
	return &graph{entities: make(map[string]*Entity)}
}

func (g *graph) addEntity(e Entity) {
	key := normName(e.Name)
	if exist, ok := g.entities[key]; ok {
		exist.Freq += e.Freq
		if len(e.Description) > len(exist.Description) {
			exist.Description = e.Description
		}
		exist.ChunkRefs = mergeRefs(exist.ChunkRefs, e.ChunkRefs)
		return
	}
	cp := e
	cp.ChunkRefs = append([]string(nil), e.ChunkRefs...)
	g.entities[key] = &cp
}

func (g *graph) addRelation(r Relation) {
	g.relations = append(g.relations, r)
}

func (g *graph) entityNames() []string {
	out := make([]string, 0, len(g.entities))
	for _, e := range g.entities {
		out = append(out, e.Name)
	}
	return out
}

// Ingest 构建图谱：分块 -> 并发抽取 -> 合并去重 -> 向量化入库
func (s *Service) Ingest(ctx context.Context, docID, source, text string) (entities int, relations int, err error) {
	chunks := s.splitter.Chunk(text)
	if len(chunks) == 0 {
		return 0, 0, fmt.Errorf("no chunks generated (empty text?)")
	}

	// 并发抽取 + 合并去重（实体按 name 归一化，关系按 source|target|relation）
	results := s.extractChunks(ctx, chunks)
	entMap, relMap, err := mergeExtractions(docID, results)
	if err != nil {
		return 0, 0, err
	}

	// 与库中已有实体合并（跨文档去重）
	docPrefix := docID + "#"
	if err := s.mergeExistingEntities(ctx, entMap, docPrefix); err != nil {
		return 0, 0, err
	}

	// 实体向量化入库
	ents := sortedEntities(entMap)
	contents := make([]string, len(ents))
	for i, e := range ents {
		contents[i] = entityContent(e)
	}
	entVecs, err := s.embed.Embed(ctx, contents)
	if err != nil {
		return 0, 0, fmt.Errorf("embed entities: %w", err)
	}

	// 关系向量化（与实体一起先算完，失败时旧版本图谱仍然可用）
	rels := sortedRelations(relMap)
	relDescs := make([]string, len(rels))
	for i, r := range rels {
		relDescs[i] = relationContent(r)
	}
	relVecs, err := s.embed.Embed(ctx, relDescs)
	if err != nil {
		return 0, 0, fmt.Errorf("embed relations: %w", err)
	}

	// 旧版本清理：摘掉本文档的全部旧引用，只删「没有别人支撑」的节点/边，
	// 共享节点保留并改写 refs。放在所有 embedding 之后，前面任何一步失败
	// 都不会动到已有图谱。
	if _, _, derr := s.store.DetachDocRefs(ctx, docPrefix); derr != nil {
		return 0, 0, fmt.Errorf("清理旧图谱引用: %w", derr)
	}

	if err := s.store.InsertEntities(ctx, ents, contents, entVecs); err != nil {
		return 0, 0, err
	}
	if err := s.store.InsertRelations(ctx, rels, relVecs); err != nil {
		return 0, 0, err
	}
	return len(ents), len(rels), nil
}

// extractionResult 单个分块的抽取结果
type extractionResult struct {
	idx int
	ex  *Extraction
	err error
}

// extractChunks 并发抽取各分块的实体关系（信号量限流 4），按分块顺序返回结果。
func (s *Service) extractChunks(ctx context.Context, chunks []string) []extractionResult {
	results := make([]extractionResult, len(chunks))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, ch := range chunks {
		wg.Add(1)
		go func(i int, ch string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ex, err := s.extractor.Extract(ctx, ch)
			results[i] = extractionResult{idx: i, ex: ex, err: err}
		}(i, ch)
	}
	wg.Wait()
	return results
}

// mergeExtractions 合并各分块抽取结果：实体按 name 归一化去重，关系按 source|target|relation 去重；
// 任一分块抽取失败时返回第一个错误（按分块顺序）。
func mergeExtractions(docID string, results []extractionResult) (map[string]*Entity, map[string]*Relation, error) {
	entMap := make(map[string]*Entity)
	relMap := make(map[string]*Relation)
	for _, r := range results {
		if r.err != nil {
			return nil, nil, fmt.Errorf("extract chunk %d: %w", r.idx, r.err)
		}
		ref := refOf(docID, r.idx)
		for _, e := range r.ex.Entities {
			key := normName(e.Name)
			if exist, ok := entMap[key]; ok {
				exist.Freq++
				if len(e.Description) > len(exist.Description) {
					exist.Description = e.Description
				}
				exist.ChunkRefs = mergeRefs(exist.ChunkRefs, []string{ref})
			} else {
				cp := e
				cp.Freq = 1
				cp.ChunkRefs = []string{ref}
				entMap[key] = &cp
			}
		}
		for _, rel := range r.ex.Relations {
			key := normName(rel.Source) + "|" + normName(rel.Target) + "|" + normName(rel.Relation)
			if exist, ok := relMap[key]; ok {
				exist.Weight++
				exist.ChunkRefs = mergeRefs(exist.ChunkRefs, []string{ref})
			} else {
				cp := rel
				cp.Weight = 1
				cp.ChunkRefs = []string{ref}
				relMap[key] = &cp
			}
		}
	}
	return entMap, relMap, nil
}

// mergeExistingEntities 与库中已有实体合并（跨文档去重）。
// 合并前先摘掉「本文档自己的旧引用」：否则重新入库时旧版本引用会被原样
// 合并进新节点，等于把过期内容永久固化在图里。
func (s *Service) mergeExistingEntities(ctx context.Context, entMap map[string]*Entity, docPrefix string) error {
	names := make([]string, 0, len(entMap))
	for _, e := range entMap {
		names = append(names, e.Name)
	}
	existing, err := s.store.ExistingEntities(ctx, names)
	if err != nil {
		return err
	}
	for k, e := range entMap {
		if old, ok := existing[normName(e.Name)]; ok {
			others := dropPrefixRefs(old.ChunkRefs, docPrefix)
			e.Freq += len(others)
			if len(old.Description) > len(e.Description) {
				e.Description = old.Description
			}
			e.ChunkRefs = mergeRefs(e.ChunkRefs, others)
			entMap[k] = e
		}
	}
	return nil
}

// Stats 图谱规模统计
type Stats struct {
	Entities  int64 `json:"entities"`
	Relations int64 `json:"relations"`
}

// Stats 返回实体与关系数量
func (s *Service) Stats(ctx context.Context) (Stats, error) {
	ents, rels, err := s.store.Counts(ctx)
	if err != nil {
		return Stats{}, err
	}
	return Stats{Entities: ents, Relations: rels}, nil
}

// DeleteDocGraph 删除指定文档的图谱贡献：只被它引用的节点/边删除，
// 与其他文档共享的节点保留但摘掉该文档的引用（否则删了文档、图谱里还挂着它的旧证据）
func (s *Service) DeleteDocGraph(ctx context.Context, docID string) (entities int, relations int, err error) {
	return s.store.DetachDocRefs(ctx, docID+"#")
}

// DocGraph 取某文档贡献的实体与关系（文档详情弹层「图谱」Tag 的数据源）
func (s *Service) DocGraph(ctx context.Context, docID string, limit int) ([]Entity, []Relation, error) {
	return s.store.DocGraph(ctx, docID, limit)
}

// dropPrefixRefs 去掉属于该文档的引用，保留其他来源的
func dropPrefixRefs(refs []string, prefix string) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		if strings.HasPrefix(r, prefix) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func sortedEntities(m map[string]*Entity) []Entity {
	out := make([]Entity, 0, len(m))
	for _, e := range m {
		out = append(out, *e)
	}
	return out
}

func sortedRelations(m map[string]*Relation) []Relation {
	out := make([]Relation, 0, len(m))
	for _, r := range m {
		out = append(out, *r)
	}
	return out
}
