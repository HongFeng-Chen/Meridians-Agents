// graph.go GraphRAG 图集合存储：实体（BM25+Dense）与关系边（Dense）。
package repo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go_agent/internal/biz/rag/graphrag"
	"go_agent/internal/data/milvusdb"
	models "go_agent/internal/data/milvusdb/models"

	"github.com/milvus-io/milvus/client/v2/column"
	"github.com/milvus-io/milvus/client/v2/entity"
	"github.com/milvus-io/milvus/client/v2/milvusclient"
)

// GraphStore GraphRAG 的两个图集合：实体（BM25+Dense）与关系边（Dense）
type GraphStore struct {
	*milvusdb.Client
	entityColl   string
	relationColl string
}

var _ graphrag.Store = (*GraphStore)(nil)

// NewGraphStore 创建图存储（复用主集合的连接）
func NewGraphStore(c *milvusdb.Client) graphrag.Store {
	base := c.Collection()
	return &GraphStore{
		Client:       c,
		entityColl:   base + "_graph_entities",
		relationColl: base + "_graph_relations",
	}
}

// EnsureCollections 创建实体/关系集合（若不存在）
func (g *GraphStore) EnsureCollections(ctx context.Context) error {
	cli := g.CLI()
	has, err := cli.HasCollection(ctx, milvusclient.NewHasCollectionOption(g.entityColl))
	if err != nil {
		return fmt.Errorf("检查实体集合: %w", err)
	}
	if !has {
		err = cli.CreateCollection(ctx,
			milvusclient.NewCreateCollectionOption(g.entityColl, models.EntitySchema(g.entityColl, g.Dim())).
				WithIndexOptions(
					milvusclient.NewCreateIndexOption(g.entityColl, models.EntityFieldDense, models.HNSWCosine(models.EntityFieldDense)),
					milvusclient.NewCreateIndexOption(g.entityColl, models.EntityFieldSparse, models.BM25Index()),
				))
		if err != nil {
			return fmt.Errorf("create entity collection: %w", err)
		}
	}
	if err := g.load(ctx, g.entityColl); err != nil {
		return err
	}

	has, err = cli.HasCollection(ctx, milvusclient.NewHasCollectionOption(g.relationColl))
	if err != nil {
		return fmt.Errorf("检查关系集合: %w", err)
	}
	if !has {
		err = cli.CreateCollection(ctx,
			milvusclient.NewCreateCollectionOption(g.relationColl, models.RelationSchema(g.relationColl, g.Dim())).
				WithIndexOptions(
					milvusclient.NewCreateIndexOption(g.relationColl, models.RelationFieldDense, models.HNSWCosine(models.RelationFieldDense)),
				))
		if err != nil {
			return fmt.Errorf("create relation collection: %w", err)
		}
	}
	return g.load(ctx, g.relationColl)
}

func (g *GraphStore) load(ctx context.Context, coll string) error {
	timeout := g.LoadTimeout()
	task, err := g.CLI().LoadCollection(ctx, milvusclient.NewLoadCollectionOption(coll))
	if err != nil {
		return fmt.Errorf("load %s: %w", coll, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := task.Await(waitCtx); err != nil {
		return fmt.Errorf("等待集合 %s 加载完成（上限 %s）: %w", coll, timeout, err)
	}
	return nil
}

// InsertEntities 批量写入实体（已合并去重后的结果）
func (g *GraphStore) InsertEntities(ctx context.Context, ents []graphrag.Entity, contents []string, vectors [][]float32) error {
	if len(ents) == 0 {
		return nil
	}
	refs := make([]string, len(ents))
	freqs := make([]int64, len(ents))
	for i, e := range ents {
		b, _ := json.Marshal(e.ChunkRefs)
		refs[i] = string(b)
		freqs[i] = int64(e.Freq)
	}
	_, err := g.CLI().Insert(ctx, milvusclient.NewColumnBasedInsertOption(g.entityColl,
		column.NewColumnVarChar(models.EntityFieldName, stringSlice(len(ents), func(i int) string { return ents[i].Name })),
		column.NewColumnVarChar(models.EntityFieldType, stringSlice(len(ents), func(i int) string { return ents[i].Type })),
		column.NewColumnVarChar(models.EntityFieldDescription, stringSlice(len(ents), func(i int) string { return ents[i].Description })),
		column.NewColumnInt64(models.EntityFieldFreq, freqs),
		column.NewColumnVarChar(models.EntityFieldRefs, refs),
		column.NewColumnVarChar(models.EntityFieldSource, contents),
		column.NewColumnFloatVector(models.EntityFieldDense, g.Dim(), vectors),
	))
	if err != nil {
		return fmt.Errorf("insert entities: %w", err)
	}
	return nil
}

// InsertRelations 批量写入关系边
func (g *GraphStore) InsertRelations(ctx context.Context, rels []graphrag.Relation, vectors [][]float32) error {
	if len(rels) == 0 {
		return nil
	}
	refs := make([]string, len(rels))
	weights := make([]float64, len(rels))
	for i, r := range rels {
		b, _ := json.Marshal(r.ChunkRefs)
		refs[i] = string(b)
		weights[i] = r.Weight
	}
	_, err := g.CLI().Insert(ctx, milvusclient.NewColumnBasedInsertOption(g.relationColl,
		column.NewColumnVarChar(models.RelationFieldSource, stringSlice(len(rels), func(i int) string { return rels[i].Source })),
		column.NewColumnVarChar(models.RelationFieldTarget, stringSlice(len(rels), func(i int) string { return rels[i].Target })),
		column.NewColumnVarChar(models.RelationFieldRelation, stringSlice(len(rels), func(i int) string { return rels[i].Relation })),
		column.NewColumnVarChar(models.RelationFieldDescription, stringSlice(len(rels), func(i int) string { return rels[i].Description })),
		column.NewColumnDouble(models.RelationFieldWeight, weights),
		column.NewColumnVarChar(models.RelationFieldRefs, refs),
		column.NewColumnFloatVector(models.RelationFieldDense, g.Dim(), vectors),
	))
	if err != nil {
		return fmt.Errorf("insert relations: %w", err)
	}
	return nil
}

// ExistingEntities 按名字批量查询已存在实体（跨文档去重合并用）
func (g *GraphStore) ExistingEntities(ctx context.Context, names []string) (map[string]graphrag.Entity, error) {
	out := make(map[string]graphrag.Entity)
	if len(names) == 0 {
		return out, nil
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = quoteStr(n)
	}
	rs, err := g.CLI().Query(ctx, milvusclient.NewQueryOption(g.entityColl).
		WithFilter(fmt.Sprintf("%s in [%s]", models.EntityFieldName, strings.Join(quoted, ","))).
		WithOutputFields(models.EntityFieldName, models.EntityFieldType, models.EntityFieldDescription, models.EntityFieldFreq, models.EntityFieldRefs).
		WithLimit(len(names)*4))
	if err != nil {
		return nil, fmt.Errorf("query existing entities: %w", err)
	}
	for _, e := range parseEntities(rs) {
		out[normKey(e.Name)] = e
	}
	return out, nil
}

// SearchEntities 混合检索实体（BM25 + Dense，RRF 融合）
func (g *GraphStore) SearchEntities(ctx context.Context, question string, qvec []float32, topK int) ([]graphrag.Entity, error) {
	if topK <= 0 {
		topK = 8
	}
	denseReq := milvusclient.NewAnnRequest(models.EntityFieldDense, topK, entity.FloatVector(qvec))
	sparseReq := milvusclient.NewAnnRequest(models.EntityFieldSparse, topK, entity.Text(question))

	resultSets, err := g.CLI().HybridSearch(ctx,
		milvusclient.NewHybridSearchOption(g.entityColl, topK, denseReq, sparseReq).
			WithReranker(milvusclient.NewRRFReranker().WithK(60)).
			WithOutputFields(models.EntityFieldName, models.EntityFieldType, models.EntityFieldDescription, models.EntityFieldFreq, models.EntityFieldRefs))
	if err != nil {
		return nil, fmt.Errorf("hybrid search entities: %w", err)
	}
	if len(resultSets) == 0 {
		return nil, nil
	}
	return parseEntities(resultSets[0]), nil
}

// RelationsOf 查询与给定实体相连的边（1 度扩展）
func (g *GraphStore) RelationsOf(ctx context.Context, names []string, limit int) ([]graphrag.Relation, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 200
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = quoteStr(n)
	}
	inList := strings.Join(quoted, ",")
	rs, err := g.CLI().Query(ctx, milvusclient.NewQueryOption(g.relationColl).
		WithFilter(fmt.Sprintf("%s in [%s] || %s in [%s]", models.RelationFieldSource, inList, models.RelationFieldTarget, inList)).
		WithOutputFields(models.RelationFieldSource, models.RelationFieldTarget, models.RelationFieldRelation, models.RelationFieldDescription, models.RelationFieldWeight, models.RelationFieldRefs).
		WithLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("query relations: %w", err)
	}
	return parseRelations(rs), nil
}

// EntitiesByNames 按名字批量取回实体描述（多跳扩展后的节点补全）
func (g *GraphStore) EntitiesByNames(ctx context.Context, names []string) ([]graphrag.Entity, error) {
	if len(names) == 0 {
		return nil, nil
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = quoteStr(n)
	}
	rs, err := g.CLI().Query(ctx, milvusclient.NewQueryOption(g.entityColl).
		WithFilter(fmt.Sprintf("%s in [%s]", models.EntityFieldName, strings.Join(quoted, ","))).
		WithOutputFields(models.EntityFieldName, models.EntityFieldType, models.EntityFieldDescription, models.EntityFieldFreq, models.EntityFieldRefs).
		WithLimit(len(names)))
	if err != nil {
		return nil, fmt.Errorf("query entities by names: %w", err)
	}
	return parseEntities(rs), nil
}

// Counts 实体与关系总数
func (g *GraphStore) Counts(ctx context.Context) (int64, int64, error) {
	ents, err := collectionCount(ctx, g.CLI(), g.entityColl)
	if err != nil {
		return 0, 0, err
	}
	rels, err := collectionCount(ctx, g.CLI(), g.relationColl)
	if err != nil {
		return 0, 0, err
	}
	return ents, rels, nil
}
