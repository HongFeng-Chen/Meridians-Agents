package rag

import (
	"context"
	"errors"
	"go_agent/internal/biz/rag/graphrag"
	"go_agent/internal/conf"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeStore struct {
	mu         sync.Mutex
	chunks     []string
	inserts    int
	lastFilter string // 最近一次 HybridSearch 收到的过滤表达式（隔离断言用）
	// 主键模拟：Milvus 是 autoID，重复入库只会新增行，旧行要显式删
	ids        []int64
	nextID     int64
	deleted    []int64
	chunkDoc   string // 最近一次入库的 docID（假存储只服务单文档测试）
	failInsert bool   // 模拟写入失败（验证「新版本没写成，旧版本不动」）
}

func (f *fakeStore) EnsureCollection(ctx context.Context) error { return nil }

func (f *fakeStore) Insert(ctx context.Context, docID, source string, chunks []string, vecs [][]float32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failInsert {
		return errors.New("milvus 不可用")
	}
	f.chunks = append(f.chunks, chunks...)
	f.chunkDoc = docID
	for range chunks {
		f.ids = append(f.ids, f.nextID)
		f.nextID++
	}
	f.inserts++
	return nil
}

func (f *fakeStore) HybridSearch(ctx context.Context, q string, vec []float32, topK int, filter string) ([]Hit, error) {
	f.mu.Lock()
	f.lastFilter = filter
	f.mu.Unlock()
	return []Hit{{DocID: "d1", Source: "a.txt", Text: "命中片段", Score: 0.9}}, nil
}

func (f *fakeStore) GetTexts(ctx context.Context, filter string, limit int) ([]Hit, error) {
	return nil, nil
}

func (f *fakeStore) Count(ctx context.Context) (int64, error) { return int64(len(f.chunks)), nil }

func (f *fakeStore) IDsOfDoc(ctx context.Context, docID string) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]int64, len(f.ids))
	copy(out, f.ids)
	return out, nil
}

func (f *fakeStore) DeleteByIDs(ctx context.Context, ids []int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, ids...)
	return int64(len(ids)), nil
}

func (f *fakeStore) DeleteDoc(ctx context.Context, docID string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := int64(len(f.chunks))
	f.chunks = nil
	return n, nil
}

type fakeGraphStore struct{}

func (fakeGraphStore) EnsureCollections(ctx context.Context) error { return nil }

func (fakeGraphStore) InsertEntities(ctx context.Context, ents []graphrag.Entity, contents []string, vectors [][]float32) error {
	return nil
}

func (fakeGraphStore) InsertRelations(ctx context.Context, rels []graphrag.Relation, vectors [][]float32) error {
	return nil
}

func (fakeGraphStore) ExistingEntities(ctx context.Context, names []string) (map[string]graphrag.Entity, error) {
	return map[string]graphrag.Entity{}, nil
}

func (fakeGraphStore) SearchEntities(ctx context.Context, question string, qvec []float32, topK int) ([]graphrag.Entity, error) {
	return []graphrag.Entity{{Name: "Milvus", Type: "技术", Description: "向量库", Freq: 1}}, nil
}

func (fakeGraphStore) RelationsOf(ctx context.Context, names []string, limit int) ([]graphrag.Relation, error) {
	return nil, nil
}

func (fakeGraphStore) EntitiesByNames(ctx context.Context, names []string) ([]graphrag.Entity, error) {
	return nil, nil
}

func (fakeGraphStore) Counts(ctx context.Context) (int64, int64, error) { return 1, 0, nil }

func (fakeGraphStore) DetachDocRefs(ctx context.Context, prefix string) (int, int, error) {
	return 0, 0, nil
}

func (fakeGraphStore) DocGraph(ctx context.Context, docID string, limit int) ([]graphrag.Entity, []graphrag.Relation, error) {
	return nil, nil, nil
}

type fakeRepo struct {
	mu   sync.Mutex
	docs map[string]*Document
}

func newFakeRepo() *fakeRepo { return &fakeRepo{docs: make(map[string]*Document)} }

func (f *fakeRepo) Upsert(ctx context.Context, doc *Document) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *doc
	cp.UpdatedAt = time.Now()
	if old, ok := f.docs[doc.DocID]; ok {
		cp.CreatedAt = old.CreatedAt
	} else {
		cp.CreatedAt = cp.UpdatedAt
	}
	f.docs[doc.DocID] = &cp
	return nil
}

func (f *fakeRepo) Get(ctx context.Context, docID string) (*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.docs[docID]; ok {
		cp := *d
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeRepo) List(ctx context.Context, tenantID, userID, scope string, limit int) ([]Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Document, 0, len(f.docs))
	for _, d := range f.docs {
		if !Visible(d, tenantID, userID) {
			continue
		}
		if scope != "" && d.Scope != scope {
			continue
		}
		out = append(out, *d)
	}
	return out, nil
}

// ListDocIDs 该租户该用户文档 ID 白名单（检索隔离用）
func (f *fakeRepo) ListDocIDs(ctx context.Context, tenantID, userID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.docs))
	for _, d := range f.docs {
		if !Visible(d, tenantID, userID) {
			continue
		}
		out = append(out, d.DocID)
	}
	return out, nil
}

// ListDocIDsBySpaces 空间授权的白名单：命中空间，或未迁移（SpaceID 为空）时按三层作用域。
func (f *fakeRepo) ListDocIDsBySpaces(ctx context.Context, tenantID, userID string, spaceIDs []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	set := make(map[string]bool, len(spaceIDs))
	for _, id := range spaceIDs {
		set[id] = true
	}
	out := make([]string, 0, len(f.docs))
	for _, d := range f.docs {
		if d.SpaceID != "" && set[d.SpaceID] {
			out = append(out, d.DocID)
			continue
		}
		if d.SpaceID == "" && Visible(d, tenantID, userID) {
			out = append(out, d.DocID)
		}
	}
	return out, nil
}

// ListBySpace 按空间精确匹配返回文档（知识空间树按节点查看）。
func (f *fakeRepo) ListBySpace(_ context.Context, spaceID string, limit int) ([]Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Document, 0)
	for _, d := range f.docs {
		if d.SpaceID == spaceID {
			out = append(out, *d)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// UpdateSpaceID 移动文档到目标空间。
func (f *fakeRepo) UpdateSpaceID(_ context.Context, docID, spaceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.docs[docID]
	if !ok {
		return errors.New("doc not found")
	}
	d.SpaceID = spaceID
	return nil
}

func (f *fakeRepo) Delete(ctx context.Context, docID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.docs, docID)
	return nil
}

func (f *fakeRepo) Count(ctx context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.docs)), nil
}

type fakeCache struct {
	mu         sync.Mutex
	answers    map[string]*Answer
	invalidSet int
	locks      map[string]bool
}

func newFakeCache() *fakeCache {
	return &fakeCache{answers: make(map[string]*Answer), locks: make(map[string]bool)}
}

func (f *fakeCache) GetAnswer(ctx context.Context, key string) (*Answer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.answers[key]
	return a, ok
}

func (f *fakeCache) PutAnswer(ctx context.Context, key string, ans *Answer, ttl time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[key] = ans
}

func (f *fakeCache) Invalidate(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = make(map[string]*Answer)
	f.invalidSet++
	return nil
}

func (f *fakeCache) TryLock(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.locks[key] {
		return false, nil
	}
	f.locks[key] = true
	return true, nil
}

func (f *fakeCache) Unlock(ctx context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.locks, key)
	return nil
}

type fakeEmbedder struct{}

func (fakeEmbedder) Dim() int { return 8 }

func (fakeEmbedder) Model() string { return "fake-embed" }

func (fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, 8)
		v[0] = float32(i + 1)
		out[i] = v
	}
	return out, nil
}

func (fakeEmbedder) EmbedOne(ctx context.Context, text string) ([]float32, error) {
	return make([]float32, 8), nil
}

type fakeLLM struct {
	mu         sync.Mutex
	calls      int
	lastSystem string
	lastUser   string
}

func (f *fakeLLM) Chat(ctx context.Context, system, user string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastSystem = system
	f.lastUser = user
	return "基于资料的答案", nil
}

func (f *fakeLLM) ChatTemp(ctx context.Context, system, user string, temp float64) (string, error) {
	return `{"entities":[{"name":"Milvus","type":"技术","description":"向量库"}],"relations":[]}`, nil
}

func (f *fakeLLM) Model() string { return "fake-llm" }

// fakePrompter 模拟管理端提示词：按 key 返回自定义内容并记录调用
type fakePrompter struct {
	mu   sync.Mutex
	tpl  map[string]string
	seen []string
}

func (f *fakePrompter) Render(ctx context.Context, key string, vars map[string]string) (string, error) {
	f.mu.Lock()
	f.seen = append(f.seen, key)
	f.mu.Unlock()
	tpl, ok := f.tpl[key]
	if !ok {
		return "", errors.New("prompt not found: " + key)
	}
	for k, v := range vars {
		tpl = strings.ReplaceAll(tpl, "{{"+k+"}}", v)
	}
	return tpl, nil
}

// newTestRag 构建被测用例；可选传入 prompter，不传则走内置提示词回落
func newTestRag(t *testing.T, prompter ...Prompter) (*Rag, *fakeStore, *fakeRepo, *fakeCache, *fakeLLM) {
	t.Helper()
	store := &fakeStore{}
	repo := newFakeRepo()
	cache := newFakeCache()
	llmClient := &fakeLLM{}
	cfg := &conf.Data{
		Embedding: &conf.Data_Embedding{Dimension: 8},
		Rag: &conf.Data_Rag{
			TopK: 5, TopN: 3, MaxChunk: 100, Overlap: 20, EmbedBatch: 2,
			GraphTopK: 2, GraphHops: 1, GraphMaxEdges: 10, GraphMaxEntities: 3, GraphMaxRelations: 3,
		},
	}
	var p Prompter
	if len(prompter) > 0 {
		p = prompter[0]
	}
	r, err := NewRag(store, fakeGraphStore{}, repo, cache, cache, fakeEmbedder{}, llmClient, p, nil, nil, cfg)
	if err != nil {
		t.Fatalf("NewRag: %v", err)
	}
	return r, store, repo, cache, llmClient
}
