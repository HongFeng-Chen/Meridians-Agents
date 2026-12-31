package agentfactory

// 用例层单测：内存 fake 依赖，覆盖工厂护栏、执行图、多 Agent 委派、trace 与任务生命周期。

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// ———— fakes ————

// —— 快照（测试用内存实现，只增不改） ——

// —— checkpoint（O2/O3 测试用：内存保存全部快照，支持恢复与续跑断言）——

// ———— 工厂护栏 ————

func TestFactoryGuardrails(t *testing.T) {
	u, repo, _ := newTestUseCase(t, &fakeChatter{})

	// 白名单拒绝未知能力
	if _, err := u.Factory().Create(context.Background(), SourceManual, AgentInput{
		Name: "x", AgentKey: "x-agent", Capabilities: []string{"mcp:not_exists"},
	}); !errors.Is(err, ErrCapabilityDeny) {
		t.Fatalf("未知能力应被拒绝, got %v", err)
	}

	// 防自举：LLM 源不能携带 create_agent
	if _, err := u.Factory().Create(context.Background(), SourceLLM, AgentInput{
		Name: "self", AgentKey: "self-agent", Capabilities: []string{CapFactory},
	}); !errors.Is(err, ErrBootStrapDeny) {
		t.Fatalf("LLM 自举应被拒绝, got %v", err)
	}

	// 人工源可以带 create_agent（管理员权限）
	d1, err := u.Factory().Create(context.Background(), SourceManual, AgentInput{
		Name: "管理员", AgentKey: "admin-agent", Capabilities: []string{CapFactory},
	})
	if err != nil {
		t.Fatalf("manual create_agent 应允许: %v", err)
	}
	if d1.Sandbox {
		t.Fatal("manual 创建默认不进沙箱")
	}

	// 沙箱不能带委派能力（先建一个可委派目标）
	if _, err := u.Factory().Create(context.Background(), SourceManual, AgentInput{
		Name: "调研", AgentKey: "research-agent", Description: "调研助手",
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := u.Factory().Create(context.Background(), SourceManual, AgentInput{
		Name: "沙箱", AgentKey: "sandbox-agent", Sandbox: true, Capabilities: []string{"agent:research-agent"},
	}); !errors.Is(err, ErrInvalidDef) {
		t.Fatalf("沙箱带委派能力应被拒绝, got %v", err)
	}

	// 沙箱与委派互斥：更新路径同样拦截（先建非沙箱可委派，再切沙箱）
	upd, err := u.Factory().Create(context.Background(), SourceManual, AgentInput{
		Name: "调度", AgentKey: "dispatch-agent", Capabilities: []string{"agent:research-agent"},
	})
	if err != nil {
		t.Fatalf("create dispatch: %v", err)
	}
	if _, err := u.UpdateDef(context.Background(), upd.ID, AgentInput{
		Name: "调度", AgentKey: "dispatch-agent", Sandbox: true, Capabilities: []string{"agent:research-agent"},
	}); !errors.Is(err, ErrInvalidDef) {
		t.Fatalf("更新为沙箱时带委派能力应被拒绝, got %v", err)
	}
	// 关闭委派后再切沙箱应放行
	if _, err := u.UpdateDef(context.Background(), upd.ID, AgentInput{
		Name: "调度", AgentKey: "dispatch-agent", Sandbox: true, Capabilities: nil,
	}); err != nil {
		t.Fatalf("移除委派能力后切沙箱应允许: %v", err)
	}
	if _, err := u.UpdateDef(context.Background(), upd.ID, AgentInput{
		Name: "调度", AgentKey: "dispatch-agent", Sandbox: false, Capabilities: []string{"agent:research-agent"},
	}); err != nil {
		t.Fatalf("关闭沙箱后可恢复委派能力: %v", err)
	}

	// 配额：当前已 3 个（admin / research / dispatch），补 7 个到上限 10
	for i := 0; i < 7; i++ {
		if _, err := u.Factory().Create(context.Background(), SourceManual, AgentInput{
			Name: fmt.Sprintf("填充%d", i), AgentKey: fmt.Sprintf("filler-%d", i),
		}); err != nil {
			t.Fatalf("create filler %d: %v", i, err)
		}
	}
	if _, err := u.Factory().Create(context.Background(), SourceManual, AgentInput{
		Name: "超编", AgentKey: "over-agent",
	}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("配额应拒绝, got %v", err)
	}
	if n, _ := repo.CountDefs(context.Background()); n != 10 {
		t.Fatalf("配额 10, got %d", n)
	}
}

// ———— ReAct 执行图 ————

func TestReactFlow(t *testing.T) {
	chat := &fakeChatter{script: []string{
		`{"thought": "先算一下", "action": {"name": "mcp:demo__calc", "args": {"a": 1, "b": 2}}}`,
		`{"thought": "有结果了", "final": "计算结果是 3"}`,
	}}
	u, _, cache := newTestUseCase(t, chat)
	if _, err := u.CreateDef(context.Background(), AgentInput{
		Name: "计算助手", AgentKey: "calc-agent", Capabilities: []string{"mcp:demo__calc"}, MaxTurns: 5,
	}); err != nil {
		t.Fatalf("CreateDef: %v", err)
	}
	task, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "calc-agent", Input: "算 1+2"})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	if len(cache.queue) != 1 {
		t.Fatalf("任务应已入队")
	}
	final := runTask(t, u, task.ID)
	if final.Status != TaskSucceeded {
		t.Fatalf("status=%s err=%s", final.Status, final.ErrorMsg)
	}
	if final.Result != "计算结果是 3" {
		t.Fatalf("result=%q", final.Result)
	}
	if final.Progress != 100 {
		t.Fatalf("progress=%d", final.Progress)
	}
	types := u.repo.(*fakeRepo).eventTypes(final.ID)
	// status → snapshot（P3：本次执行钉住的配置快照）→ thought → tool_call → …
	expect := []string{EventStatus, EventSnapshot, EventThought, EventToolCall, EventToolResult, EventThought, EventFinal, EventStatus}
	if len(types) != len(expect) {
		t.Fatalf("事件序列 = %v, 期望 %v", types, expect)
	}
	for i := range expect {
		if types[i] != expect[i] {
			t.Fatalf("事件[%d] = %s, 期望 %s（全部=%v）", i, types[i], expect[i], types)
		}
	}
}

// ———— 多 Agent 委派 ————

func TestDelegation(t *testing.T) {
	// worker-agent 委派 research-agent（simple 图）
	chat := &fakeChatter{script: []string{
		// worker 第 1 轮：委派
		`{"thought": "需要调研", "action": {"name": "agent:research-agent", "args": {"input": "调研 MCP"}}}`,
		// research-agent（simple 图，内联执行，紧随其后消费）
		`调研完成：MCP 一切正常`,
		// worker 第 2 轮：汇总
		`{"thought": "汇总完成", "final": "调研结论：MCP 可行"}`,
	}}
	u, _, _ := newTestUseCase(t, chat)
	if _, err := u.CreateDef(context.Background(), AgentInput{
		Name: "调研助手", AgentKey: "research-agent", GraphType: GraphSimple, Description: "专职调研",
	}); err != nil {
		t.Fatalf("create research: %v", err)
	}
	if _, err := u.CreateDef(context.Background(), AgentInput{
		Name: "工作者", AgentKey: "worker-agent", Capabilities: []string{"agent:research-agent"},
	}); err != nil {
		t.Fatalf("create worker: %v", err)
	}
	task, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "worker-agent", Input: "搞定 MCP"})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	final := runTask(t, u, task.ID)
	if final.Status != TaskSucceeded || final.Result != "调研结论：MCP 可行" {
		t.Fatalf("worker final: status=%s result=%q err=%s", final.Status, final.Result, final.ErrorMsg)
	}
	// 子任务链路
	kids := u.repo.(*fakeRepo).taskIDsByParent(final.ID)
	if len(kids) != 1 {
		t.Fatalf("应有 1 个子任务, got %v", kids)
	}
	child, _ := u.repo.GetTask(context.Background(), kids[0])
	if child.AgentKey != "research-agent" || child.Depth != 1 || child.Status != TaskSucceeded {
		t.Fatalf("子任务异常: %+v", child)
	}
	if child.Result != "调研完成：MCP 一切正常" {
		t.Fatalf("子任务 result=%q", child.Result)
	}
	// 父任务 trace 有 delegate 事件
	types := u.repo.(*fakeRepo).eventTypes(final.ID)
	found := false
	for _, e := range types {
		if e == EventDelegate {
			found = true
		}
	}
	if !found {
		t.Fatalf("父任务 trace 缺少 delegate 事件: %v", types)
	}
}

// ———— 会话链路 conv_id 传递 ————

func TestConvIDInheritance(t *testing.T) {
	// 会话编排提交的任务：根任务带 ConvID，委派产生的子任务必须继承，
	// 否则任务内的 MCP / 记忆 / RAG 落 op_histories 时 conv_id 为空（HANDOVER 5.2）。
	chat := &fakeChatter{script: []string{
		// worker 第 1 轮：委派
		`{"thought": "需要调研", "action": {"name": "agent:research-agent", "args": {"input": "调研 MCP"}}}`,
		// research-agent（simple 图，内联执行）
		`调研完成`,
		// worker 第 2 轮：汇总
		`{"thought": "汇总完成", "final": "done"}`,
	}}
	u, _, _ := newTestUseCase(t, chat)
	if _, err := u.CreateDef(context.Background(), AgentInput{
		Name: "调研助手", AgentKey: "research-agent", GraphType: GraphSimple, Description: "专职调研",
	}); err != nil {
		t.Fatalf("create research: %v", err)
	}
	if _, err := u.CreateDef(context.Background(), AgentInput{
		Name: "工作者", AgentKey: "worker-agent", Capabilities: []string{"agent:research-agent"},
	}); err != nil {
		t.Fatalf("create worker: %v", err)
	}
	task, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "worker-agent", Input: "搞定 MCP", ConvID: "conv-42"})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	if task.ConvID != "conv-42" {
		t.Fatalf("根任务 ConvID 应为 conv-42, got %q", task.ConvID)
	}
	final := runTask(t, u, task.ID)
	if final.Status != TaskSucceeded || final.ConvID != "conv-42" {
		t.Fatalf("根任务: status=%s conv=%q", final.Status, final.ConvID)
	}
	kids := u.repo.(*fakeRepo).taskIDsByParent(final.ID)
	if len(kids) != 1 {
		t.Fatalf("应有 1 个子任务, got %v", kids)
	}
	child, _ := u.repo.GetTask(context.Background(), kids[0])
	if child.ConvID != "conv-42" {
		t.Fatalf("子任务应继承 ConvID=conv-42, got %q", child.ConvID)
	}
}

// ———— 沙箱拒绝委派 ————

func TestSandboxDenyDelegation(t *testing.T) {
	// 沙箱 Agent 在白名单校验时已经不能带委派能力；这里验证运行时兜底：
	// 人工把已存白名单的 Agent 改成 sandbox（UpdateDef 校验会拒绝），因此绕过路径只剩运行时检查。
	chat := &fakeChatter{script: []string{
		`{"thought": "试试委派", "action": {"name": "agent:research-agent", "args": {"input": "x"}}}`,
		`{"thought": "只能直答", "final": "直接回答"}`,
		`子任务不应执行`,
	}}
	u, _, _ := newTestUseCase(t, chat)
	if _, err := u.CreateDef(context.Background(), AgentInput{
		Name: "调研", AgentKey: "research-agent", GraphType: GraphSimple,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := u.CreateDef(context.Background(), AgentInput{
		Name: "受限", AgentKey: "limited-agent",
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// 直接篡改 repo 模拟「白名单校验后被降级为沙箱」的兜底场景
	repo := u.repo.(*fakeRepo)
	repo.mu.Lock()
	for id, d := range repo.defs {
		if d.AgentKey == "limited-agent" {
			d.Sandbox = true
			repo.defs[id] = d
		}
	}
	repo.mu.Unlock()

	task, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "limited-agent", Input: "试试"})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	final := runTask(t, u, task.ID)
	if final.Status != TaskSucceeded || final.Result != "直接回答" {
		t.Fatalf("沙箱委派失败后应继续直答: status=%s result=%q err=%s", final.Status, final.Result, final.ErrorMsg)
	}
	kids := u.repo.(*fakeRepo).taskIDsByParent(final.ID)
	if len(kids) != 0 {
		t.Fatalf("沙箱不应产生子任务, got %v", kids)
	}
}

// ———— 取消 ————

func TestCancelPendingTask(t *testing.T) {
	u, _, _ := newTestUseCase(t, &fakeChatter{})
	if _, err := u.CreateDef(context.Background(), AgentInput{Name: "闲聊", AgentKey: "chat-agent", GraphType: GraphSimple}); err != nil {
		t.Fatalf("create: %v", err)
	}
	task, err := u.SubmitTask(context.Background(), TaskInput{AgentKey: "chat-agent", Input: "hi"})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	cancelled, err := u.CancelTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	if cancelled.Status != TaskCanceled {
		t.Fatalf("status=%s", cancelled.Status)
	}
	// 重试后回到 pending 并重新入队
	retried, err := u.RetryTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("RetryTask: %v", err)
	}
	if retried.Status != TaskPending {
		t.Fatalf("retry status=%s", retried.Status)
	}
}

// ———— LLM 元编程入口 ————

// ———— 任务锁（Redlock）与终态归档 ————

// ———— 优雅停机 ————
