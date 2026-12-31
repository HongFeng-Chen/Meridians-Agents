package memory

import (
	"context"
	"strings"
	"testing"
	"time"

	"go_agent/internal/biz/rag"
	"go_agent/internal/biz/rag/graphrag"
	"go_agent/internal/conf"

	"google.golang.org/protobuf/types/known/durationpb"
)

// ---------- fakes ----------

// ---------- 规则与检索历史（接口满足即可，测试不覆盖） ----------

// ---------- helpers ----------

func newTestUseCase(t *testing.T, graphOn bool) (*UseCase, *fakeRepo, *fakeShort, *fakeVec, *fakeGraph, *fakeLLM) {
	t.Helper()
	repo := newFakeRepo()
	short := &fakeShort{session: map[string][]Message{}}
	vec := newFakeVec()
	graph := &fakeGraph{}
	llm := &fakeLLM{}
	c := &conf.Data{
		Memory: &conf.Data_Memory{
			ShortTTL:     durationpb.New(time.Hour),
			RecallTopK:   5,
			GraphEnabled: graphOn,
			HistoryLimit: 10,
		},
	}
	u, err := New(repo, short, vec, graph, fakeEmbed{}, llm, fakePrompter{}, nil, c)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return u, repo, short, vec, graph, llm
}

// ---------- tests ----------

// Remember：写入 MySQL + 向量化 + 图谱抽取，重复内容去重
func TestRememberAndDedup(t *testing.T) {
	u, repo, _, vec, graph, _ := newTestUseCase(t, true)
	res, err := u.Remember(context.Background(), RememberInput{
		Content: "用户偏好简洁的回答",
		Kind:    KindPreference,
	})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if res.Deduped {
		t.Fatal("首次写入不应去重")
	}
	if res.Memory.ID == "" || res.Memory.Checksum == "" {
		t.Fatal("缺少 ID 或 checksum")
	}
	if len(vec.items) != 1 {
		t.Fatalf("应写入 1 条向量，实际 %d", len(vec.items))
	}
	if len(graph.insertedEnts) != 2 || len(graph.insertedRels) != 1 {
		t.Fatalf("图谱应写入 2 实体 1 关系，实际 %d/%d", len(graph.insertedEnts), len(graph.insertedRels))
	}
	// 引用必须带归属：mem::<user>::<memoryID>#0（图谱与 RAG 共用，靠引用区分归属）
	wantRef := memoryRef(res.Memory.UserID, res.Memory.ID)
	for _, e := range graph.insertedEnts {
		if len(e.ChunkRefs) != 1 || e.ChunkRefs[0] != wantRef {
			t.Fatalf("实体引用错误: %v，want %s", e.ChunkRefs, wantRef)
		}
	}
	if repo.mems[res.Memory.ID].Entities != 2 {
		t.Fatal("图谱统计未回填 MySQL")
	}

	// 同内容再次写入 → 去重
	res2, err := u.Remember(context.Background(), RememberInput{Content: "用户偏好简洁的回答"})
	if err != nil {
		t.Fatalf("Remember 2: %v", err)
	}
	if !res2.Deduped {
		t.Fatal("重复内容应被去重")
	}
	if res2.Memory.ID != res.Memory.ID {
		t.Fatalf("去重应复用原 ID: %s != %s", res2.Memory.ID, res.Memory.ID)
	}
	if len(vec.items) != 1 {
		t.Fatalf("去重后不应新增向量，实际 %d", len(vec.items))
	}
}

// 过期记忆：Recall 跳过、Purge 清理
func TestExpiryAndPurge(t *testing.T) {
	u, repo, _, vec, graph, _ := newTestUseCase(t, false)

	// 已过期的记忆
	past := time.Now().Add(-time.Hour)
	expired := &LongTermMemory{
		ID: "mem-exp", UserID: "default", Kind: KindFact,
		Content: "过期记忆", Checksum: "c-exp", ExpiresAt: &past,
	}
	_ = repo.Save(context.Background(), expired)
	vec.items["mem-exp"] = []float32{0.1}

	// 未过期的记忆
	future := time.Now().Add(24 * time.Hour)
	ok := &LongTermMemory{
		ID: "mem-ok", UserID: "default", Kind: KindFact,
		Content: "有效记忆", Checksum: "c-ok", ExpiresAt: &future,
	}
	_ = repo.Save(context.Background(), ok)
	vec.items["mem-ok"] = []float32{0.2}

	vec.hits = []RecalledMemory{
		{LongTermMemory: &LongTermMemory{ID: "mem-exp"}, Score: 0.9},
		{LongTermMemory: &LongTermMemory{ID: "mem-ok"}, Score: 0.8},
	}
	res, err := u.Recall(context.Background(), "记忆", "", 0, false, RecallSourceAPI)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(res.Memories) != 1 || res.Memories[0].ID != "mem-ok" {
		t.Fatalf("应只召回未过期记忆，实际 %+v", res.Memories)
	}

	// PurgeExpired 只清理过期条目
	n, err := u.PurgeExpired(context.Background(), 0)
	if err != nil {
		t.Fatalf("PurgeExpired: %v", err)
	}
	if n != 1 {
		t.Fatalf("应清理 1 条，实际 %d", n)
	}
	if _, ok := vec.items["mem-exp"]; ok {
		t.Fatal("过期记忆的向量未删除")
	}
	if _, ok := vec.items["mem-ok"]; !ok {
		t.Fatal("有效记忆的向量不应被删除")
	}
	// 前缀带归属：删除只清理本条记忆的引用，不会误删同 ID 的他人节点
	if !strings.HasPrefix(graph.deleted[0], memoryRefDocPrefix("default", "mem-exp")) {
		t.Fatalf("图谱孤儿清理前缀错误: %v", graph.deleted)
	}
}

// TTL 入参：ttl_days 转换成 expires_at
func TestRememberTTL(t *testing.T) {
	u, repo, _, _, _, _ := newTestUseCase(t, false)
	res, err := u.Remember(context.Background(), RememberInput{Content: "临时事实", TTL: 48 * time.Hour})
	if err != nil {
		t.Fatalf("Remember: %v", err)
	}
	m, _ := repo.Get(context.Background(), res.Memory.ID)
	if m.ExpiresAt == nil {
		t.Fatal("TTL 未转换为 expires_at")
	}
	if d := time.Until(*m.ExpiresAt); d < 47*time.Hour || d > 48*time.Hour {
		t.Fatalf("过期时间不在预期范围: %s", d)
	}
}

// Answer：短期历史 + 长期召回 + LLM，并把本轮问答写回短期记忆
func TestAnswerFlow(t *testing.T) {
	u, _, short, _, _, llm := newTestUseCase(t, false)

	ok := &LongTermMemory{ID: "mem-1", UserID: "default", Kind: KindFact, Content: "用户叫小明", Checksum: "c1"}
	vecItems := u.vec.(*fakeVec)
	vecItems.hits = []RecalledMemory{{LongTermMemory: ok, Score: 0.9}}

	ans, err := u.Answer(context.Background(), "sess-1", "", "我叫什么名字？")
	if err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if !strings.Contains(ans.Answer, "[M1]") {
		t.Fatalf("回答应引用记忆编号: %s", ans.Answer)
	}
	if llm.calls != 1 {
		t.Fatalf("LLM 应调用 1 次，实际 %d", llm.calls)
	}
	// 本轮问答写回短期记忆
	n, _ := short.Len(context.Background(), "sess-1")
	if n != 2 {
		t.Fatalf("短期记忆应有 2 条，实际 %d", n)
	}
	msgs, _ := short.History(context.Background(), "sess-1", 10)
	if msgs[0].Role != "user" || msgs[1].Role != "assistant" {
		t.Fatalf("消息顺序错误: %+v", msgs)
	}
}

// 图谱召回：实体种子 -> 关系扩展 -> 子图上下文
func TestRecallWithGraph(t *testing.T) {
	u, _, _, vec, graph, _ := newTestUseCase(t, false)
	// 实体必须带本人引用：图谱召回按引用归属裁剪，无归属节点视为他人数据
	graph.seeds = []graphrag.Entity{{Name: "Milvus", Type: "技术", Freq: 3, ChunkRefs: []string{memoryRef("default", "m1")}}}
	graph.relsOf = []graphrag.Relation{{
		Source: "Milvus", Target: "Redis", Relation: "配合使用", Weight: 2,
		ChunkRefs: []string{memoryRef("default", "m1")},
	}}

	res, err := u.Recall(context.Background(), "检索架构", "", 0, true, RecallSourceAPI)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if res.Graph == nil {
		t.Fatal("应返回图谱上下文")
	}
	if len(res.Graph.Entities) != 1 {
		t.Fatalf("实体数错误: %d", len(res.Graph.Entities))
	}
	if len(res.Graph.Relations) != 1 {
		t.Fatalf("关系数错误: %d", len(res.Graph.Relations))
	}
	_ = vec
}

// 短期记忆：追加/清空，TTL 生效
func TestShortTermOps(t *testing.T) {
	u, _, short, _, _, _ := newTestUseCase(t, false)
	ctx := context.Background()
	if err := u.AppendMessage(ctx, "s1", "user", "你好"); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := u.AppendMessage(ctx, "s1", "", "空角色默认 user"); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	msgs, _ := u.History(ctx, "s1", 0)
	if len(msgs) != 2 || msgs[1].Role != "user" {
		t.Fatalf("历史消息错误: %+v", msgs)
	}
	if err := u.AppendMessage(ctx, "s1", "", ""); err == nil {
		t.Fatal("空 content 应报错")
	}
	if short.ttls[0] != time.Hour {
		t.Fatalf("TTL 应来自配置: %s", short.ttls[0])
	}
	_ = u.ClearSession(ctx, "s1")
	n, _ := u.SessionLen(ctx, "s1")
	if n != 0 {
		t.Fatal("清空后应无消息")
	}
}

// Delete：MySQL + 向量 + 图谱三处同时清理
func TestDeleteMemory(t *testing.T) {
	u, repo, _, vec, graph, _ := newTestUseCase(t, false)
	res, _ := u.Remember(context.Background(), RememberInput{Content: "待删除", Graph: boolPtr(false)})
	id := res.Memory.ID
	vec.items[id] = []float32{0.3}

	if _, err := u.Delete(context.Background(), id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := vec.items[id]; ok {
		t.Fatal("向量未删除")
	}
	if len(graph.deleted) != 1 || !strings.HasPrefix(graph.deleted[0], memoryRefDocPrefix("default", id)) {
		t.Fatalf("图谱清理前缀错误: %v", graph.deleted)
	}
	if _, err := u.Get(context.Background(), id); err != ErrNotFound {
		t.Fatalf("删除后应返回 ErrNotFound，实际 %v", err)
	}
	_ = repo
}

// Recall：向量命中但 MySQL 已删除 -> 跳过（向量残留防御）
func TestRecallSkipsMissingRepo(t *testing.T) {
	u, _, _, vec, _, _ := newTestUseCase(t, false)
	vec.hits = []RecalledMemory{
		{LongTermMemory: &LongTermMemory{ID: "mem-ghost"}, Score: 0.9},
	}
	res, err := u.Recall(context.Background(), "查询", "", 0, false, RecallSourceAPI)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(res.Memories) != 0 {
		t.Fatalf("MySQL 无记录时应跳过，实际 %+v", res.Memories)
	}
}

func boolPtr(b bool) *bool { return &b }

// 编译期确认接口实现
var (
	_ rag.Embedder = fakeEmbed{}
	_ GraphStore   = (*fakeGraph)(nil)
)

// 记忆图谱跨用户隔离（SEC-007）：
// 图谱集合与 RAG 共用、检索没有用户维度，所以召回结果必须按引用归属裁剪。
// 断言「他人的实体/关系不出现」且「保留下来的实体不含他人引用」。
func TestRecallGraphScopedByUser(t *testing.T) {
	u, _, _, _, graph, _ := newTestUseCase(t, false)
	shared := []string{memoryRef("alice", "a1"), memoryRef("bob", "b1")}
	graph.seeds = []graphrag.Entity{
		{Name: "Milvus", ChunkRefs: shared},                            // 双方都引用
		{Name: "BobOnly", ChunkRefs: []string{memoryRef("bob", "b1")}}, // 只属于 Bob
	}
	graph.relsOf = []graphrag.Relation{
		{Source: "Milvus", Target: "Redis", Relation: "配合使用", ChunkRefs: shared},
		{Source: "BobOnly", Target: "Milvus", Relation: "私有关系", ChunkRefs: []string{memoryRef("bob", "b1")}},
	}

	res, err := u.Recall(context.Background(), "检索架构", "alice", 0, true, RecallSourceAPI)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if res.Graph == nil {
		t.Fatal("应返回图谱上下文")
	}
	if len(res.Graph.Entities) != 1 || res.Graph.Entities[0].Name != "Milvus" {
		t.Fatalf("只应保留本人引用的实体，实际 %+v", res.Graph.Entities)
	}
	for _, ref := range res.Graph.Entities[0].ChunkRefs {
		if strings.Contains(ref, "bob") {
			t.Fatalf("实体仍带他人引用: %v", res.Graph.Entities[0].ChunkRefs)
		}
	}
	if len(res.Graph.Relations) != 1 {
		t.Fatalf("只应保留本人引用的关系，实际 %+v", res.Graph.Relations)
	}
	for _, ref := range res.Graph.Relations[0].ChunkRefs {
		if strings.Contains(ref, "bob") {
			t.Fatalf("关系仍带他人引用: %v", res.Graph.Relations[0].ChunkRefs)
		}
	}

	// Bob 视角：能看到的实体集合不同（同一份数据，不同视图）
	resBob, err := u.Recall(context.Background(), "检索架构", "bob", 0, true, RecallSourceAPI)
	if err != nil {
		t.Fatalf("Recall(bob): %v", err)
	}
	if len(resBob.Graph.Entities) != 2 {
		t.Fatalf("Bob 应看到 2 个实体，实际 %d", len(resBob.Graph.Entities))
	}
	// 交叉检查：Bob 视图里不能出现 alice 的引用
	for _, e := range resBob.Graph.Entities {
		for _, ref := range e.ChunkRefs {
			if strings.Contains(ref, "alice") {
				t.Fatalf("Bob 视图出现 alice 引用: %s %v", e.Name, e.ChunkRefs)
			}
		}
	}
}
