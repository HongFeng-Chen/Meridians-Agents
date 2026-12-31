package agentfactory

import (
	"context"
	"fmt"
	"go_agent/internal/biz/skill"
	"strings"
	"testing"
)

// fakeSkills 技能库 fake（测 skill: 能力目录与调用）
type fakeSkills struct {
	skills []skill.Skill
}

func (f *fakeSkills) List(_ context.Context, fl skill.Filter) ([]skill.Skill, error) {
	out := make([]skill.Skill, 0, len(f.skills))
	for _, s := range f.skills {
		if fl.Enabled != nil && s.Enabled != *fl.Enabled {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func (f *fakeSkills) Get(_ context.Context, name string) (*skill.Skill, error) {
	for i := range f.skills {
		if f.skills[i].Name == name {
			return &f.skills[i], nil
		}
	}
	return nil, fmt.Errorf("技能 %s 不存在", name)
}

// 技能能力：目录列启用技能、调用加载 SKILL.md、未启用报错
func TestSkillCapability(t *testing.T) {
	chat := &fakeChatter{script: []string{`{"final":"ok"}`, `{"final":"ok"}`, `{"final":"ok"}`}}
	u, _, _ := newTestUseCase(t, chat)
	u.catalog = NewCatalog(fakeTools{}, func(ctx context.Context) ([]AgentDef, error) { return nil, nil },
		&fakeSkills{skills: []skill.Skill{
			{Name: "document-pro", Version: "1.0.0", Title: "文档处理", Description: "pdf 解析工作流", Enabled: true, Content: "# 工作流：用 pdfplumber 提取文本"},
			{Name: "disabled-one", Version: "0.9.0", Title: "停用技能", Enabled: false, Content: "x"},
		}}, nil)

	ctx := context.Background()
	// 目录：只含启用技能
	schemas, err := u.catalog.Schemas(ctx)
	if err != nil {
		t.Fatalf("Schemas: %v", err)
	}
	var names []string
	for _, s := range schemas {
		if s.Type == "skill" {
			names = append(names, s.Name)
		}
	}
	if len(names) != 1 || names[0] != "skill:document-pro" {
		t.Fatalf("skill schemas = %v, want [skill:document-pro]", names)
	}

	// 调用：返回 SKILL.md 内容（白名单内 → 放行）
	rec := &Recorder{u: u, task: &Task{ID: 1}, def: &AgentDef{
		AgentKey: "doc-agent", Name: "文档 Agent", Capabilities: []string{"skill:document-pro"},
	}}
	out, err := u.InvokeDispatch(ctx, "skill:document-pro", map[string]any{"purpose": "解析财报"}, rec)
	if err != nil {
		t.Fatalf("InvokeDispatch(skill): %v", err)
	}
	if !strings.Contains(out, "pdfplumber") || !strings.Contains(out, "使用目的：解析财报") {
		t.Fatalf("技能内容缺失: %q", truncateRunes(out, 120))
	}

	// 未启用技能报错：白名单里写了也不行（授权 ≠ 资源可用，两处各自把关）
	recBoth := &Recorder{u: u, task: &Task{ID: 1}, def: &AgentDef{
		AgentKey: "doc-agent", Name: "文档 Agent",
		Capabilities: []string{"skill:document-pro", "skill:disabled-one"},
	}}
	if _, err := u.InvokeDispatch(ctx, "skill:disabled-one", nil, recBoth); err == nil {
		t.Fatal("调用未启用技能应报错")
	}

	// 白名单校验走 Known（目录里有 → 通过）
	ok, err := u.catalog.Known(ctx, "skill:document-pro")
	if err != nil || !ok {
		t.Fatalf("Known(skill:document-pro) = %v, %v", ok, err)
	}
}

// chatWith 路由：LLMSource 非空走 ChatSource，空则走 ChatTemp
func TestChatWithRoutesByLLMSource(t *testing.T) {
	chat := &fakeChatter{script: []string{`{"final":"ok"}`, `{"final":"ok"}`}}
	u, _, _ := newTestUseCase(t, chat)

	def := &AgentDef{Name: "a", LLMSource: "qwen", GraphType: "simple"}
	if _, err := u.chatWith(context.Background(), def, "sys", "hi"); err != nil {
		t.Fatalf("chatWith(source): %v", err)
	}
	if len(chat.srcCalls) != 1 || chat.srcCalls[0] != "qwen" {
		t.Fatalf("srcCalls = %v, want [qwen]", chat.srcCalls)
	}

	def2 := &AgentDef{Name: "b", GraphType: "simple"}
	if _, err := u.chatWith(context.Background(), def2, "sys", "hi"); err != nil {
		t.Fatalf("chatWith(default): %v", err)
	}
	if len(chat.srcCalls) != 1 {
		t.Fatalf("未指定数据源不应走 ChatSource, srcCalls = %v", chat.srcCalls)
	}
}

// fakeSkillRT 可执行技能 fake：在 fakeSkills 之上实现 SkillRuntimePort
type fakeSkillRT struct {
	fakeSkills
	executed []skill.RuntimeRequest
	result   *skill.RuntimeResult
}

func (f *fakeSkillRT) Execute(_ context.Context, req skill.RuntimeRequest) (*skill.RuntimeResult, error) {
	f.executed = append(f.executed, req)
	if f.result != nil {
		return f.result, nil
	}
	return &skill.RuntimeResult{
		ExecutionID: "exec_test", SkillName: req.SkillName, Mode: skill.ModeRemote,
		Status: skill.ExecSucceeded, Text: "[技能 远程执行成功]",
	}, nil
}

func (f *fakeSkillRT) GetExecution(_ context.Context, id string) (*skill.Execution, error) {
	return &skill.Execution{ID: id, SkillName: "pdf-analysis", Status: skill.ExecSucceeded,
		Output: `{"pages":12}`, Mode: skill.ModeAsync, TenantID: "t1"}, nil
}

// 可执行技能：目录表述必须区分「加载说明」与「调用远程能力」，
// 调用时参数直接作为 input（purpose 只是给模型的说明字段）
func TestExecutableSkillCapability(t *testing.T) {
	chat := &fakeChatter{script: []string{`{"final":"ok"}`}}
	u, _, _ := newTestUseCase(t, chat)
	rt := &fakeSkillRT{fakeSkills: fakeSkills{skills: []skill.Skill{
		{
			Name: "pdf-analysis", Version: "1.0.0", Title: "PDF 分析", Enabled: true, Content: "# x",
			Execution: skill.ExecutionSpec{Mode: skill.ModeRemote, Endpoint: "http://127.0.0.1:9101", Handler: "pdf_analysis"},
		},
		{
			Name: "long-job", Version: "1.0.0", Title: "长任务", Enabled: true,
			Execution: skill.ExecutionSpec{Mode: skill.ModeAsync},
		},
	}}}
	u.catalog = NewCatalog(fakeTools{}, func(ctx context.Context) ([]AgentDef, error) { return nil, nil }, rt, nil)

	schemas, err := u.catalog.Schemas(context.Background())
	if err != nil {
		t.Fatalf("Schemas: %v", err)
	}
	byName := map[string]CapabilitySchema{}
	for _, s := range schemas {
		byName[s.Name] = s
	}
	if s := byName["skill:pdf-analysis"]; !strings.Contains(s.Description, "调用远程技能") {
		t.Fatalf("远程技能描述应说明是远程调用: %q", s.Description)
	}
	if _, ok := byName["skill:status"]; !ok {
		t.Fatal("存在异步技能时应提供 skill:status")
	}

	rec := &Recorder{u: u, task: &Task{ID: 7, TenantID: "t1"}, def: &AgentDef{
		AgentKey: "doc-agent", Capabilities: []string{"skill:pdf-analysis"},
	}}
	out, err := u.InvokeDispatch(context.Background(), "skill:pdf-analysis",
		map[string]any{"file_id": "f1", "purpose": "解析架构"}, rec)
	if err != nil {
		t.Fatalf("InvokeDispatch: %v", err)
	}
	if !strings.Contains(out, "远程执行成功") {
		t.Fatalf("应返回运行时结果: %q", out)
	}
	if len(rt.executed) != 1 {
		t.Fatalf("运行时调用次数 = %d, want 1", len(rt.executed))
	}
	got := rt.executed[0]
	if got.TaskID != "7" || got.TenantID != "t1" || got.AgentKey != "doc-agent" {
		t.Fatalf("运行时请求上下文丢失: %+v", got)
	}
	if _, ok := got.Input["purpose"]; ok {
		t.Fatalf("purpose 不该进 input: %+v", got.Input)
	}
	if got.Input["file_id"] != "f1" || got.Purpose != "解析架构" {
		t.Fatalf("参数拆分错误: input=%+v purpose=%q", got.Input, got.Purpose)
	}

	// skill:status 查询：状态与输出回给模型
	statusOut, err := u.InvokeDispatch(context.Background(), "skill:status",
		map[string]any{"execution_id": "exec_test"},
		&Recorder{u: u, task: &Task{ID: 7, TenantID: "t1"}, def: &AgentDef{
			AgentKey: "doc-agent", Capabilities: []string{"skill:status"},
		}})
	if err != nil {
		t.Fatalf("skill:status: %v", err)
	}
	if !strings.Contains(statusOut, "pages") {
		t.Fatalf("状态查询应带输出: %q", statusOut)
	}
}
