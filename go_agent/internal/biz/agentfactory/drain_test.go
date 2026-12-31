package agentfactory

import (
	"context"
	"errors"
	"go_agent/internal/biz/llm"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTaskLockLifecycle(t *testing.T) {
	lock := newFakeLock()
	repo := newFakeRepo()
	cache := newFakeCache()
	u, err := New(repo, fakeVec{}, cache, lock, &fakeChatter{script: []string{`{"final":"ok"}`}}, fakeEmb{}, fakeTools{}, nil, nil, Options{DefaultMaxTurns: 6, WorkerCount: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := u.CreateDef(context.Background(), AgentInput{Name: "闲聊", AgentKey: "chat-agent", GraphType: GraphSimple}); err != nil {
		t.Fatalf("create: %v", err)
	}
	task, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "chat-agent", Input: "hi"})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	runTask(t, u, task.ID)
	lock.mu.Lock()
	acquired, released, held := lock.acquired, lock.released, len(lock.held)
	lock.mu.Unlock()
	if acquired != 1 || released != 1 || held != 0 {
		t.Fatalf("锁生命周期异常: acquired=%d released=%d held=%d", acquired, released, held)
	}
}

func TestTaskLockDenyBlocksExecution(t *testing.T) {
	lock := newFakeLock()
	lock.deny = true
	repo := newFakeRepo()
	cache := newFakeCache()
	u, err := New(repo, fakeVec{}, cache, lock, &fakeChatter{}, fakeEmb{}, fakeTools{}, nil, nil, Options{DefaultMaxTurns: 6, WorkerCount: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := u.CreateDef(context.Background(), AgentInput{Name: "闲聊", AgentKey: "chat-agent", GraphType: GraphSimple}); err != nil {
		t.Fatalf("create: %v", err)
	}
	task, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "chat-agent", Input: "hi"})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	got, err := u.repo.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	def, _ := u.repo.GetDef(context.Background(), got.AgentDefID)
	if _, err := u.executeTaskNow(context.Background(), got, def); !errors.Is(err, ErrTaskLockBusy) {
		t.Fatalf("锁被占用应返回 ErrTaskLockBusy, got %v", err)
	}
	// 任务保持 pending，未被执行体污染
	after, _ := u.repo.GetTask(context.Background(), task.ID)
	if after.Status != TaskPending {
		t.Fatalf("锁被占用时任务应保持 pending, got %s", after.Status)
	}
}

// blockChatter 首次对话阻塞，直到 release 关闭或被 ctx 取消；用于模拟「执行中」的任务
type blockChatter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockChatter) Chat(ctx context.Context, system, user string) (string, error) {
	return b.ChatTemp(ctx, system, user, 0)
}

func (b *blockChatter) ChatSource(ctx context.Context, _ string, system, user string, temperature float64) (string, error) {
	return b.ChatTemp(ctx, system, user, temperature)
}

func (b *blockChatter) ChatOpts(ctx context.Context, o llm.ChatOptions) (string, error) {
	return b.ChatTemp(ctx, o.System, o.User, o.Temperature)
}

func (b *blockChatter) ChatTemp(ctx context.Context, _, _ string, _ float64) (string, error) {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return `{"final":"ok"}`, nil
}

func (b *blockChatter) Model() string { return "block-model" }

// TestDrainWaitsForInFlightTask 优雅停机等执行中的任务跑完：Drain 期间任务不被中断，
// 结束后任务正常成功，Drain 才返回。
func TestDrainWaitsForInFlightTask(t *testing.T) {
	chat := &blockChatter{started: make(chan struct{}), release: make(chan struct{})}
	u, repo, _ := newTestUseCase(t, chat)
	if _, err := u.CreateDef(context.Background(), AgentInput{Name: "闲聊", AgentKey: "chat-agent", GraphType: GraphSimple}); err != nil {
		t.Fatalf("create: %v", err)
	}
	task, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "chat-agent", Input: "hi"})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	if err := u.StartWorkers(); err != nil {
		t.Fatalf("StartWorkers: %v", err)
	}
	defer u.Stop()

	select {
	case <-chat.started:
	case <-time.After(3 * time.Second):
		t.Fatal("任务未开始执行")
	}

	drained := make(chan struct{})
	go func() {
		_ = u.Drain(context.Background())
		close(drained)
	}()

	// 任务还卡在 LLM 调用上，Drain 必须等着
	select {
	case <-drained:
		t.Fatal("任务未结束时 Drain 不应返回")
	case <-time.After(200 * time.Millisecond):
	}
	if u.draining.Load() != true {
		t.Fatal("Drain 后 draining 应为 true")
	}

	close(chat.release) // 放行任务
	select {
	case <-drained:
	case <-time.After(3 * time.Second):
		t.Fatal("任务结束后 Drain 应返回")
	}

	got, err := repo.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.Status != TaskSucceeded {
		t.Fatalf("优雅停机期间任务应正常完成, status=%s err=%s", got.Status, got.ErrorMsg)
	}
}

// TestDrainRejectsNewTasks 停机中不再接收新任务（避免任务入队后无人执行）
func TestDrainRejectsNewTasks(t *testing.T) {
	u, _, _ := newTestUseCase(t, &fakeChatter{script: []string{`{"final":"ok"}`}})
	if _, err := u.CreateDef(context.Background(), AgentInput{Name: "闲聊", AgentKey: "chat-agent", GraphType: GraphSimple}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := u.StartWorkers(); err != nil {
		t.Fatalf("StartWorkers: %v", err)
	}
	if err := u.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	defer u.Stop()

	if _, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "chat-agent", Input: "hi"}); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("停机中提交任务应返回 ErrShuttingDown, got %v", err)
	}
}

// TestDrainTimeoutKeepsTaskRunning 等待超时后强停：任务保持 running（下次启动重跑），
// 不会被误标成「已取消」。
func TestDrainTimeoutKeepsTaskRunning(t *testing.T) {
	chat := &blockChatter{started: make(chan struct{}), release: make(chan struct{})}
	u, repo, _ := newTestUseCase(t, chat)
	if _, err := u.CreateDef(context.Background(), AgentInput{Name: "闲聊", AgentKey: "chat-agent", GraphType: GraphSimple}); err != nil {
		t.Fatalf("create: %v", err)
	}
	task, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "chat-agent", Input: "hi"})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	if err := u.StartWorkers(); err != nil {
		t.Fatalf("StartWorkers: %v", err)
	}
	select {
	case <-chat.started:
	case <-time.After(3 * time.Second):
		t.Fatal("任务未开始执行")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := u.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	got, err := repo.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.Status != TaskRunning {
		t.Fatalf("超时强停后任务应保持 running（等下次启动重跑），got %s", got.Status)
	}
	if !strings.Contains(got.ErrorMsg, "服务停止") {
		t.Fatalf("应记录停机中断原因, got %q", got.ErrorMsg)
	}
}
