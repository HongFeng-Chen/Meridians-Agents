package memory

import (
	"context"
	"fmt"
	"go_agent/internal/biz/rag/graphrag"
	"sort"
	"strings"
	"sync"
	"time"
)

type fakeRepo struct {
	mu    sync.Mutex
	mems  map[string]*LongTermMemory
	order []string
}

func newFakeRepo() *fakeRepo { return &fakeRepo{mems: map[string]*LongTermMemory{}} }

func (f *fakeRepo) Save(ctx context.Context, m *LongTermMemory) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.mems[m.ID]; !ok {
		f.order = append(f.order, m.ID)
	}
	cp := *m
	f.mems[m.ID] = &cp
	return nil
}

func (f *fakeRepo) Get(ctx context.Context, id string) (*LongTermMemory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.mems[id]; ok {
		cp := *m
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeRepo) GetByIDs(ctx context.Context, ids []string) ([]*LongTermMemory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*LongTermMemory
	for _, id := range ids {
		if m, ok := f.mems[id]; ok {
			cp := *m
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeRepo) FindByChecksum(ctx context.Context, userID, checksum string) (*LongTermMemory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 稳定遍历，保证测试可重复
	keys := append([]string(nil), f.order...)
	sort.Strings(keys)
	for _, id := range keys {
		m := f.mems[id]
		if m.UserID == userID && m.Checksum == checksum {
			cp := *m
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakeRepo) List(ctx context.Context, userID string, includeExpired bool, limit int) ([]*LongTermMemory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*LongTermMemory
	for _, id := range f.order {
		m := f.mems[id]
		if userID != "" && m.UserID != userID {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

func (f *fakeRepo) ListExpired(ctx context.Context, limit int) ([]*LongTermMemory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	var out []*LongTermMemory
	for _, id := range f.order {
		m := f.mems[id]
		if m.ExpiresAt != nil && now.After(*m.ExpiresAt) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeRepo) Delete(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.mems, id)
	for i, v := range f.order {
		if v == id {
			f.order = append(f.order[:i], f.order[i+1:]...)
			break
		}
	}
	return nil
}

func (f *fakeRepo) Count(ctx context.Context) (int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	var total, expired int64
	for _, m := range f.mems {
		total++
		if m.ExpiresAt != nil && now.After(*m.ExpiresAt) {
			expired++
		}
	}
	return total, expired, nil
}

func (f *fakeRepo) ListRules(_ context.Context) ([]*MemoryRule, error) { return nil, nil }

func (f *fakeRepo) GetRule(_ context.Context, _ uint64) (*MemoryRule, error) { return nil, ErrNotFound }

func (f *fakeRepo) SaveRule(_ context.Context, _ *MemoryRule) error { return nil }

func (f *fakeRepo) DeleteRule(_ context.Context, _ uint64) error { return nil }

func (f *fakeRepo) CountBuiltinRules(_ context.Context) (int64, error) { return 0, nil }

func (f *fakeRepo) SaveRecallLog(_ context.Context, _ *RecallLog) error { return nil }

func (f *fakeRepo) ListRecallLogs(_ context.Context, _ string, _ int) ([]*RecallLog, error) {
	return nil, nil
}

func (f *fakeRepo) MarkRecalled(_ context.Context, _ []string, _ time.Time) error { return nil }

type fakeShort struct {
	mu      sync.Mutex
	session map[string][]Message
	ttls    []time.Duration
}

func (f *fakeShort) Append(ctx context.Context, sessionID string, msg Message, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ttls = append(f.ttls, ttl)
	f.session[sessionID] = append(f.session[sessionID], msg)
	return nil
}

func (f *fakeShort) History(ctx context.Context, sessionID string, limit int) ([]Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	msgs := f.session[sessionID]
	if len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return append([]Message(nil), msgs...), nil
}

func (f *fakeShort) Len(ctx context.Context, sessionID string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.session[sessionID])), nil
}

func (f *fakeShort) Clear(ctx context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.session, sessionID)
	return nil
}

type fakeVec struct {
	mu      sync.Mutex
	items   map[string][]float32
	hits    []RecalledMemory // Search 固定返回（简化）
	ensured int
}

func newFakeVec() *fakeVec { return &fakeVec{items: map[string][]float32{}} }

func (f *fakeVec) EnsureCollection(ctx context.Context) error { f.ensured++; return nil }

func (f *fakeVec) Insert(ctx context.Context, m *LongTermMemory, vec []float32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items[m.ID] = vec
	return nil
}

func (f *fakeVec) Search(ctx context.Context, query string, qvec []float32, topK int, userID string) ([]RecalledMemory, error) {
	return f.hits, nil
}

func (f *fakeVec) DeleteByMemory(ctx context.Context, id string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.items[id]; ok {
		delete(f.items, id)
		return 1, nil
	}
	return 0, nil
}

func (f *fakeVec) Count(ctx context.Context) (int64, error) { return int64(len(f.items)), nil }

type fakeGraph struct {
	insertedEnts []graphrag.Entity
	insertedRels []graphrag.Relation
	deleted      []string
	seeds        []graphrag.Entity
	relsOf       []graphrag.Relation
}

func (f *fakeGraph) EnsureCollections(ctx context.Context) error { return nil }

func (f *fakeGraph) InsertEntities(ctx context.Context, ents []graphrag.Entity, contents []string, vecs [][]float32) error {
	f.insertedEnts = append(f.insertedEnts, ents...)
	return nil
}

func (f *fakeGraph) InsertRelations(ctx context.Context, rels []graphrag.Relation, vecs [][]float32) error {
	f.insertedRels = append(f.insertedRels, rels...)
	return nil
}

func (f *fakeGraph) ExistingEntities(ctx context.Context, names []string) (map[string]graphrag.Entity, error) {
	return map[string]graphrag.Entity{}, nil
}

func (f *fakeGraph) SearchEntities(ctx context.Context, q string, qvec []float32, topK int) ([]graphrag.Entity, error) {
	return f.seeds, nil
}

func (f *fakeGraph) RelationsOf(ctx context.Context, names []string, limit int) ([]graphrag.Relation, error) {
	return f.relsOf, nil
}

func (f *fakeGraph) EntitiesByNames(ctx context.Context, names []string) ([]graphrag.Entity, error) {
	return nil, nil
}

func (f *fakeGraph) Counts(ctx context.Context) (int64, int64, error) { return 0, 0, nil }

func (f *fakeGraph) DetachDocRefs(ctx context.Context, prefix string) (int, int, error) {
	f.deleted = append(f.deleted, prefix)
	return 0, 0, nil
}

func (f *fakeGraph) DocGraph(ctx context.Context, docID string, limit int) ([]graphrag.Entity, []graphrag.Relation, error) {
	return nil, nil, nil
}

type fakeEmbed struct{}

func (fakeEmbed) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{0.1, 0.2}
	}
	return out, nil
}

func (fakeEmbed) EmbedOne(ctx context.Context, text string) ([]float32, error) {
	return []float32{0.1, 0.2}, nil
}

func (fakeEmbed) Dim() int { return 2 }

func (fakeEmbed) Model() string { return "fake-embed" }

type fakeLLM struct{ calls int }

func (f *fakeLLM) Chat(ctx context.Context, system, user string) (string, error) {
	f.calls++
	if !strings.Contains(system, "记忆") && !strings.Contains(system, "memory") {
		return "", fmt.Errorf("system prompt 不是记忆模板")
	}
	return "基于记忆的回答 [M1]", nil
}

func (f *fakeLLM) ChatTemp(ctx context.Context, system, user string, temp float64) (string, error) {
	return `{"entities":[{"name":"Milvus","type":"技术","description":"向量库"},{"name":"Redis","type":"技术","description":"缓存"}],"relations":[{"source":"Milvus","target":"Redis","relation":"配合使用","description":"混合架构"}]}`, nil
}

func (f *fakeLLM) Model() string { return "fake-llm" }

type fakePrompter struct{}

func (fakePrompter) Render(ctx context.Context, key string, vars map[string]string) (string, error) {
	return "", fmt.Errorf("走内置回落")
}
