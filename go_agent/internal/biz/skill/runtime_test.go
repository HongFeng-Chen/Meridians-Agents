package skill

// 运行时单测：调度、三模式执行、重试、幂等、异步派发。
//
// 全部用内存假实现（fakeStore / fakeWorker），不依赖 MySQL 与网络：
// 这些用例要验证的是「决策与账本」，不是 SQL 写法。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// —— 假仓储 ——

// —— 假 Worker ——

// —— 用例 ——

func TestExecuteLocalReturnsContent(t *testing.T) {
	uc, _, _, worker := newRuntimeCase(t, &Skill{
		Name: "doc", Version: "1.0.0", Title: "文档", Enabled: true,
		Content: "# 工作流\n用 pdfplumber 提取文本",
	})
	res, err := uc.Execute(context.Background(), RuntimeRequest{SkillName: "doc", Purpose: "解析财报"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Mode != ModeLocal || res.Status != ExecSucceeded {
		t.Fatalf("local 结果异常: %+v", res)
	}
	if !strings.Contains(res.Text, "pdfplumber") || !strings.Contains(res.Text, "使用目的：解析财报") {
		t.Fatalf("文本缺少内容或目的: %q", res.Text)
	}
	if worker.count() != 0 {
		t.Fatal("local 模式不应调用 Worker")
	}
}

func TestExecuteRemoteSuccess(t *testing.T) {
	sk := remoteSkill("pdf", ExecutionSpec{Mode: ModeRemote, TimeoutSec: 5})
	uc, _, store, worker := newRuntimeCase(t, sk)
	_, _ = store.SaveInstance(context.Background(), Instance{
		ID: "w1", SkillName: "pdf", Endpoint: "http://127.0.0.1:9001",
		MaxConcurrency: 2, Status: InstanceOnline, LastHeartbeat: time.Now(),
	})

	res, err := uc.Execute(context.Background(), RuntimeRequest{
		SkillName: "pdf", TaskID: "42", Input: map[string]any{"q": "hello"},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != ExecSucceeded || res.WorkerID != "w1" || res.Attempts != 1 {
		t.Fatalf("远程结果异常: %+v", res)
	}
	if got := res.Output["echo"]; got != "hello" {
		t.Fatalf("output 未透传: %+v", res.Output)
	}
	if worker.count() != 1 {
		t.Fatalf("worker 调用次数 = %d, want 1", worker.count())
	}
	// 账本：落一条 succeeded 记录，且带回 task/tenant
	exec, err := store.GetExecution(context.Background(), res.ExecutionID)
	if err != nil {
		t.Fatalf("执行记录缺失: %v", err)
	}
	if exec.Status != ExecSucceeded || exec.TaskID != "42" || exec.WorkerID != "w1" {
		t.Fatalf("执行记录异常: %+v", exec)
	}
	// 实例健康度：成功计数 +1，连续失败清零
	inst, _ := store.GetInstance(context.Background(), "pdf", "w1")
	if inst.Successes != 1 || inst.Failures != 0 {
		t.Fatalf("实例指标异常: %+v", inst)
	}
}

func TestExecuteRemoteRetriesAnotherInstance(t *testing.T) {
	sk := remoteSkill("pdf", ExecutionSpec{Mode: ModeRemote, TimeoutSec: 5, Retry: 1})
	uc, _, store, worker := newRuntimeCase(t, sk)
	for _, id := range []string{"bad", "good"} {
		_, _ = store.SaveInstance(context.Background(), Instance{
			ID: id, SkillName: "pdf", Endpoint: "http://127.0.0.1:9002",
			MaxConcurrency: 2, Status: InstanceOnline, LastHeartbeat: time.Now(),
		})
	}
	worker.handler = func(n int, req WorkerRequest) (*WorkerResponse, error) {
		if n == 1 {
			return nil, errors.New("连接被拒绝")
		}
		return &WorkerResponse{Success: true, Output: map[string]any{"ok": true}, WorkerID: "good"}, nil
	}

	res, err := uc.Execute(context.Background(), RuntimeRequest{SkillName: "pdf"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != ExecSucceeded || res.Attempts != 2 {
		t.Fatalf("应重试后成功: %+v", res)
	}
	if worker.count() != 2 {
		t.Fatalf("worker 调用次数 = %d, want 2", worker.count())
	}
	// 失败实例被计数：下一次调度会避开（熔断阈值 3 次）
	bad, _ := store.GetInstance(context.Background(), "pdf", "bad")
	if bad.Failures != 1 {
		t.Fatalf("失败实例未被计数: %+v", bad)
	}
}

func TestExecuteIdempotentReplay(t *testing.T) {
	sk := remoteSkill("pdf", ExecutionSpec{Mode: ModeRemote, TimeoutSec: 5, Idempotent: true})
	uc, _, store, worker := newRuntimeCase(t, sk)
	_, _ = store.SaveInstance(context.Background(), Instance{
		ID: "w1", SkillName: "pdf", Endpoint: "http://127.0.0.1:9003",
		MaxConcurrency: 2, Status: InstanceOnline, LastHeartbeat: time.Now(),
	})
	req := RuntimeRequest{
		SkillName: "pdf", TaskID: "7", Input: map[string]any{"q": "x"},
		IdempotencyKey: "task-7:pdf",
	}
	first, err := uc.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("首次执行: %v", err)
	}
	second, err := uc.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("重复执行: %v", err)
	}
	if second.Replayed != true || second.ExecutionID != first.ExecutionID {
		t.Fatalf("应回放首次结果: %+v", second)
	}
	if worker.count() != 1 {
		t.Fatalf("幂等键未生效，worker 调用 %d 次", worker.count())
	}
}

// 幂等键是调用方给的字符串，租户间撞键不能互通结果
func TestExecuteIdempotentReplayIsTenantScoped(t *testing.T) {
	sk := remoteSkill("pdf", ExecutionSpec{Mode: ModeRemote, TimeoutSec: 5, Idempotent: true})
	uc, _, store, worker := newRuntimeCase(t, sk)
	_, _ = store.SaveInstance(context.Background(), Instance{
		ID: "w1", SkillName: "pdf", Endpoint: "http://127.0.0.1:9013",
		MaxConcurrency: 2, Status: InstanceOnline, LastHeartbeat: time.Now(),
	})
	base := RuntimeRequest{SkillName: "pdf", TaskID: "7", Input: map[string]any{"q": "x"}, IdempotencyKey: "same-key"}

	a := base
	a.TenantID = "t1"
	first, err := uc.Execute(context.Background(), a)
	if err != nil {
		t.Fatalf("t1 首次执行: %v", err)
	}

	b := base
	b.TenantID = "t2"
	second, err := uc.Execute(context.Background(), b)
	if err != nil {
		t.Fatalf("t2 执行: %v", err)
	}
	if second.Replayed {
		t.Fatalf("t2 不应回放 t1 的结果: %+v", second)
	}
	if second.ExecutionID == first.ExecutionID {
		t.Fatal("两个租户拿到了同一条执行记录")
	}
	if worker.count() != 2 {
		t.Fatalf("worker 调用次数 = %d, want 2（每个租户各跑一次）", worker.count())
	}
}

// 旧实例心跳过期后仍留在表里，直连兜底不能因此失效
func TestExecuteStaticFallbackWhenInstancesAllStale(t *testing.T) {
	sk := remoteSkill("pdf", ExecutionSpec{Mode: ModeRemote, Endpoint: "http://127.0.0.1:9014", TimeoutSec: 5})
	uc, _, store, worker := newRuntimeCase(t, sk)
	_, _ = store.SaveInstance(context.Background(), Instance{
		ID: "old-worker", SkillName: "pdf", Endpoint: "http://127.0.0.1:9999",
		MaxConcurrency: 2, Status: InstanceOnline,
		LastHeartbeat: time.Now().Add(-10 * time.Minute), // 早过期 → offline
	})
	res, err := uc.Execute(context.Background(), RuntimeRequest{SkillName: "pdf"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != ExecSucceeded {
		t.Fatalf("过期实例不应挡住直连兜底: %+v", res)
	}
	if worker.count() != 1 {
		t.Fatalf("worker 调用次数 = %d, want 1", worker.count())
	}
}

func TestExecuteAsyncQueuedThenDispatched(t *testing.T) {
	sk := remoteSkill("video", ExecutionSpec{Mode: ModeAsync, TimeoutSec: 5})
	uc, _, store, worker := newRuntimeCase(t, sk)
	_, _ = store.SaveInstance(context.Background(), Instance{
		ID: "w1", SkillName: "video", Endpoint: "http://127.0.0.1:9004",
		MaxConcurrency: 2, Status: InstanceOnline, LastHeartbeat: time.Now(),
	})

	res, err := uc.Execute(context.Background(), RuntimeRequest{SkillName: "video", Input: map[string]any{"q": "v"}})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.Queued || res.Status != ExecQueued {
		t.Fatalf("异步技能应立即入队: %+v", res)
	}
	if worker.count() != 0 {
		t.Fatal("入队阶段不应调用 Worker")
	}

	n, err := uc.DispatchOnce(context.Background())
	if err != nil {
		t.Fatalf("DispatchOnce: %v", err)
	}
	if n != 1 || worker.count() != 1 {
		t.Fatalf("派发数量异常: n=%d calls=%d", n, worker.count())
	}
	exec, err := store.GetExecution(context.Background(), res.ExecutionID)
	if err != nil {
		t.Fatalf("执行记录缺失: %v", err)
	}
	if exec.Status != ExecSucceeded {
		t.Fatalf("派发后状态 = %s, want succeeded（error=%s）", exec.Status, exec.Error)
	}
}

func TestExecuteRemoteNoWorker(t *testing.T) {
	sk := remoteSkill("pdf", ExecutionSpec{Mode: ModeRemote, TimeoutSec: 2})
	uc, _, _, _ := newRuntimeCase(t, sk)
	res, err := uc.Execute(context.Background(), RuntimeRequest{SkillName: "pdf"})
	if err != nil {
		t.Fatalf("无实例不应直接报错（要让 Agent 看到失败原因）: %v", err)
	}
	if res.Status != ExecFailed || !strings.Contains(res.Text, "没有可用的技能执行实例") {
		t.Fatalf("失败结果异常: %+v", res)
	}
}

func TestExecuteStaticEndpointFallback(t *testing.T) {
	sk := remoteSkill("pdf", ExecutionSpec{Mode: ModeRemote, Endpoint: "http://127.0.0.1:9005", TimeoutSec: 5})
	uc, _, _, worker := newRuntimeCase(t, sk)
	// 没有注册实例，但技能配了直连地址：应照样能跑
	res, err := uc.Execute(context.Background(), RuntimeRequest{SkillName: "pdf"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != ExecSucceeded {
		t.Fatalf("直连地址未生效: %+v", res)
	}
	if worker.count() != 1 {
		t.Fatalf("worker 调用次数 = %d, want 1", worker.count())
	}
}

func TestExecuteDisabledSkill(t *testing.T) {
	sk := remoteSkill("pdf", ExecutionSpec{Mode: ModeRemote})
	sk.Enabled = false
	uc, _, _, _ := newRuntimeCase(t, sk)
	if _, err := uc.Execute(context.Background(), RuntimeRequest{SkillName: "pdf"}); !errors.Is(err, ErrSkillDisabled) {
		t.Fatalf("停用技能应拒绝执行: %v", err)
	}
}

func TestListInstancesMarksStaleOffline(t *testing.T) {
	sk := remoteSkill("pdf", ExecutionSpec{Mode: ModeRemote})
	uc, _, store, _ := newRuntimeCase(t, sk)
	uc.sched = NewScheduler(50*time.Millisecond, 3)
	_, _ = store.SaveInstance(context.Background(), Instance{
		ID: "w1", SkillName: "pdf", Endpoint: "http://127.0.0.1:9006",
		MaxConcurrency: 2, Status: InstanceOnline, LastHeartbeat: time.Now().Add(-time.Minute),
	})
	list, err := uc.ListInstances(context.Background(), "pdf")
	if err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	if len(list) != 1 || list[0].Status != InstanceOffline {
		t.Fatalf("心跳过期实例应标记离线: %+v", list)
	}
}

func TestSetExecutionKeepsContent(t *testing.T) {
	uc, repo, _, _ := newRuntimeCase(t, &Skill{
		Name: "doc", Version: "1.0.0", Title: "文档", Enabled: true, Content: "# 正文",
	})
	sk, err := uc.SetExecution(context.Background(), "doc", ExecutionSpec{
		Mode: ModeRemote, Endpoint: "http://127.0.0.1:9007",
	})
	if err != nil {
		t.Fatalf("SetExecution: %v", err)
	}
	if sk.Mode() != ModeRemote || sk.Content != "# 正文" {
		t.Fatalf("执行配置未更新或内容被覆盖: %+v", sk)
	}
	if stored := repo.items["doc"]; stored.Mode() != ModeRemote || stored.Content != "# 正文" {
		t.Fatalf("仓储里的技能被改坏: %+v", stored)
	}
}

func TestSpecValidation(t *testing.T) {
	if err := (ExecutionSpec{Mode: "weird"}).Valid(); !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("非法模式应报错: %v", err)
	}
	if err := (ExecutionSpec{Mode: ModeRemote, Endpoint: "file:///etc/passwd"}).Valid(); err == nil {
		t.Fatal("非法 endpoint 应报错")
	}
	if got := (ExecutionSpec{}).Normalized(); got.Mode != ModeLocal || got.TimeoutSec == 0 {
		t.Fatalf("默认值补齐异常: %+v", got)
	}
}
