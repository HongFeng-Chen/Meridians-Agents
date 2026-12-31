package agentfactory

import (
	"context"
	"errors"
	"fmt"
	"go_agent/internal/biz/llm"
	"go_agent/internal/biz/mcp"
	"sync"
	"testing"
	"time"
)

// fakeLock 可控的任务锁：默认放行；deny 后 Acquire 失败（验证互斥与释放）
type fakeLock struct {
	mu                 sync.Mutex
	deny               bool
	held               map[uint64]string
	acquired, released int
}

func newFakeLock() *fakeLock { return &fakeLock{held: map[uint64]string{}} }

func (l *fakeLock) Acquire(_ context.Context, taskID uint64, _ time.Duration) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		l.held = map[uint64]string{}
	}
	l.acquired++
	if l.deny || l.held[taskID] != "" {
		return "", false
	}
	token := fmt.Sprintf("tok-%d-%d", taskID, l.acquired)
	l.held[taskID] = token
	return token, true
}

func (l *fakeLock) Release(_ context.Context, taskID uint64, token string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[taskID] == token {
		delete(l.held, taskID)
		l.released++
	}
}

func (l *fakeLock) Extend(_ context.Context, taskID uint64, token string, _ time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held[taskID] == token
}

type fakeVec struct{}

func (fakeVec) EnsureCollection(context.Context) error { return nil }

func (fakeVec) Upsert(context.Context, []AgentDef, [][]float32) error { return nil }

func (fakeVec) Search(_ context.Context, _ []float32, topK int, _ VectorFilter) ([]VectorHit, error) {
	return nil, nil
}

func (fakeVec) Delete(context.Context, []uint64) error { return nil }

func (fakeVec) Count(context.Context) (int64, error) { return 0, nil }

type fakeCache struct {
	mu    sync.Mutex
	defs  map[uint64]*AgentDef
	queue []uint64
}

func newFakeCache() *fakeCache { return &fakeCache{defs: map[uint64]*AgentDef{}} }

func (c *fakeCache) GetDef(_ context.Context, id uint64) (*AgentDef, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.defs[id]
	return d, ok
}

func (c *fakeCache) SetDef(_ context.Context, def *AgentDef) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.defs[def.ID] = def
}

func (c *fakeCache) DeleteDefs(_ context.Context, ids []uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		delete(c.defs, id)
	}
}

func (c *fakeCache) GetTask(context.Context, uint64) (*Task, bool) { return nil, false }

func (c *fakeCache) SetTask(context.Context, *Task) {}

func (c *fakeCache) EnqueueTask(_ context.Context, id uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = append(c.queue, id)
	return nil
}

func (c *fakeCache) DequeueTask(context.Context, time.Duration) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return 0, false
	}
	id := c.queue[0]
	c.queue = c.queue[1:]
	return id, true
}

// fakeChatter 脚本化 LLM：按顺序弹出响应
type fakeChatter struct {
	mu       sync.Mutex
	script   []string
	calls    []string
	systems  []string // 完整 system prompt（用于断言能力候选集）
	srcCalls []string // ChatSource 收到的数据源名（断言 llm_source 路由）
}

func (f *fakeChatter) Chat(ctx context.Context, system, user string) (string, error) {
	return f.ChatTemp(ctx, system, user, 0)
}

func (f *fakeChatter) ChatSource(ctx context.Context, source, system, user string, temperature float64) (string, error) {
	f.mu.Lock()
	f.srcCalls = append(f.srcCalls, source)
	f.mu.Unlock()
	return f.ChatTemp(ctx, system, user, temperature)
}

func (f *fakeChatter) ChatTemp(_ context.Context, system, _ string, _ float64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, system[:min(30, len(system))])
	f.systems = append(f.systems, system)
	if len(f.script) == 0 {
		return "", errors.New("脚本耗尽")
	}
	out := f.script[0]
	f.script = f.script[1:]
	return out, nil
}

func (f *fakeChatter) ChatOpts(ctx context.Context, o llm.ChatOptions) (string, error) {
	if o.Source != "" {
		f.mu.Lock()
		f.srcCalls = append(f.srcCalls, o.Source)
		f.mu.Unlock()
	}
	return f.ChatTemp(ctx, o.System, o.User, o.Temperature)
}

func (f *fakeChatter) Model() string { return "fake-model" }

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

type fakeEmb struct{}

func (fakeEmb) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, 4)
	}
	return out, nil
}

func (fakeEmb) Dim() int { return 4 }

type fakeTools struct{}

func (fakeTools) ListTools(_ context.Context, _ mcp.ToolFilter) ([]mcp.Tool, error) {
	return []mcp.Tool{{ID: 1, UniqueName: "demo__calc", Description: "演示计算器", Enabled: true}}, nil
}

func (fakeTools) CallTool(_ context.Context, _ uint64, uniqueName string, args map[string]any) (*mcp.CallResult, error) {
	if uniqueName != "demo__calc" {
		return nil, fmt.Errorf("未知工具 %s", uniqueName)
	}
	a, _ := args["a"].(float64)
	b, _ := args["b"].(float64)
	return &mcp.CallResult{Content: []mcp.ContentPart{{Type: "text", Text: fmt.Sprintf("%v", a+b)}}}, nil
}

// newTestUseCase 组装被测用例
func newTestUseCase(t *testing.T, chat Chatter) (*UseCase, *fakeRepo, *fakeCache) {
	t.Helper()
	repo := newFakeRepo()
	cache := newFakeCache()
	u, err := New(repo, fakeVec{}, cache, &fakeLock{}, chat, fakeEmb{}, fakeTools{}, nil, nil, Options{MaxAgents: 10, DefaultMaxTurns: 6, WorkerCount: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return u, repo, cache
}

func runTask(t *testing.T, u *UseCase, id uint64) *Task {
	t.Helper()
	task, err := u.repo.GetTask(context.Background(), id)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	def, err := u.repo.GetDef(context.Background(), task.AgentDefID)
	if err != nil {
		t.Fatalf("GetDef: %v", err)
	}
	_, _ = u.executeTaskNow(context.Background(), task, def)
	final, err := u.repo.GetTask(context.Background(), id)
	if err != nil {
		t.Fatalf("GetTask after run: %v", err)
	}
	return final
}
