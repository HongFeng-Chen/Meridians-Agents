package service

// AgentFactoryService：Agent 低代码工厂域的对外实现（HTTP/gRPC 双协议共用）。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	v1 "go_agent/api/agentfactory/v1"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/biz/resource"
	"go_agent/internal/pkg/identity"
	"go_agent/internal/pkg/principal"

	kerrors "github.com/go-kratos/kratos/v3/errors"
)

type AgentFactoryService struct {
	v1.UnimplementedAgentFactoryServiceServer

	uc    *agentfactory.UseCase
	resUC *resource.UseCase
}

var (
	_ v1.AgentFactoryServiceHTTPServer = (*AgentFactoryService)(nil)
	_ v1.AgentFactoryServiceServer     = (*AgentFactoryService)(nil)
)

func NewAgentFactoryService(uc *agentfactory.UseCase, resUC *resource.UseCase) *AgentFactoryService {
	return &AgentFactoryService{uc: uc, resUC: resUC}
}

// agentResourceID Agent 在统一资源模型中的 ID（与运行时二次授权 agentfactory/authz.go 一致）。
func agentResourceID(agentKey string) string { return "agent:" + strings.TrimSpace(agentKey) }

// registerAgentResource 创建 Agent 后登记资源：归属人 = 当前令牌主体，租户 = 当前令牌租户。
// 登记失败必须回滚 Agent 定义，否则会出现「创建成功但没人能再管理」的孤儿。
func (s *AgentFactoryService) registerAgentResource(ctx context.Context, def *v1.AgentDef) error {
	if s.resUC == nil || def == nil {
		return nil
	}
	p := principal.From(ctx)
	_, err := s.resUC.Register(ctx, p, &resource.Resource{
		ResourceID:   agentResourceID(def.GetAgentKey()),
		ResourceType: resource.TypeAgent,
		TenantID:     p.TenantID,
		OwnerID:      p.SubjectID,
		Name:         def.GetName(),
		Description:  def.GetDescription(),
		Visibility:   resource.VisibilityPrivate,
	})
	return err
}

// requireAgentPermission Agent 级资源判权（read/execute/update/delete）。
// 管理员保持全平台能力；未登记的历史 Agent 放行（兼容升级，与运行时二次授权同策略）。
func (s *AgentFactoryService) requireAgentPermission(ctx context.Context, agentKey, action string) error {
	if s.resUC == nil {
		return nil
	}
	if identity.AdminAllowed(ctx) {
		return nil
	}
	rid := agentResourceID(agentKey)
	registered, err := s.resUC.Registered(ctx, rid)
	if err != nil {
		return err
	}
	if !registered {
		return nil
	}
	ok, err := s.resUC.Check(ctx, principal.From(ctx), rid, action)
	if err != nil {
		return err
	}
	if !ok {
		return kerrors.Forbidden("FORBIDDEN", "无权"+action+"该 Agent（需归属人或被共享授权）")
	}
	return nil
}

// ———— 统计与能力 ————

func (s *AgentFactoryService) GetAgentFactoryStats(ctx context.Context, _ *v1.GetAgentFactoryStatsRequest) (*v1.AgentFactoryStats, error) {
	st, err := s.uc.Stats(ctx)
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return &v1.AgentFactoryStats{
		Agents:        st.Agents,
		EnabledAgents: st.EnabledAgents,
		LlmBorn:       st.LLMBorn,
		Sandboxed:     st.Sandboxed,
		Vectorized:    st.Vectorized,
		Tasks:         st.Tasks,
		Pending:       st.Pending,
		Running:       st.Running,
		Succeeded:     st.Succeeded,
		Failed:        st.Failed,
		Canceled:      st.Canceled,
		Capabilities:  st.Capabilities,
	}, nil
}

func (s *AgentFactoryService) ListCapabilities(ctx context.Context, _ *v1.ListCapabilitiesRequest) (*v1.ListCapabilitiesReply, error) {
	caps, err := s.uc.Capabilities(ctx)
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := make([]*v1.CapabilitySchema, 0, len(caps))
	for _, c := range caps {
		out = append(out, &v1.CapabilitySchema{
			Name:        c.Name,
			Type:        c.Type,
			Description: c.Description,
			ArgsExample: c.ArgsExample,
			Disabled:    c.Disabled,
		})
	}
	return &v1.ListCapabilitiesReply{Capabilities: out}, nil
}

// ———— Agent 定义 ————

func (s *AgentFactoryService) ListAgentDefs(ctx context.Context, req *v1.ListAgentDefsRequest) (*v1.ListAgentDefsReply, error) {
	f := agentfactory.DefFilter{
		Keyword: req.GetKeyword(),
		Source:  req.GetSource(),
		Limit:   int(req.GetLimit()),
	}
	f.Enabled = parseBoolFilter(req.GetEnabled())
	// 归属过滤：管理员看全部；普通用户按租户 + 资源级授权过滤。
	// 未登记的历史 Agent（升级前创建的）保持可见，避免升级即丢数据。
	if !identity.AdminAllowed(ctx) {
		p := principal.From(ctx)
		f.TenantID = p.TenantID
		registered, err := s.resUC.ListRegisteredIDs(ctx, resource.TypeAgent)
		if err != nil {
			return nil, mapAgentFactoryErr(err)
		}
		visible, err := s.resUC.List(ctx, p, resource.Filter{ResourceType: resource.TypeAgent})
		if err != nil {
			return nil, mapAgentFactoryErr(err)
		}
		known := make(map[string]bool, len(registered))
		for _, rid := range registered {
			known[rid] = true
		}
		keys := make([]string, 0, len(visible))
		for _, r := range visible {
			keys = append(keys, strings.TrimPrefix(r.ResourceID, "agent:"))
		}
		// 历史 Agent（没有 resource_metadata 记录）按 owner 字段兜底：
		// owner 为空/default 视为同租户可见，其他归属人不可见。
		defs, err := s.uc.ListDefs(ctx, agentfactory.DefFilter{TenantID: p.TenantID, Limit: 1000})
		if err != nil {
			return nil, mapAgentFactoryErr(err)
		}
		granted := make(map[string]bool, len(keys))
		for _, k := range keys {
			granted[k] = true
		}
		for _, d := range defs {
			if granted[d.AgentKey] {
				continue // 已在 visible 列表里
			}
			if !known[agentResourceID(d.AgentKey)] && (d.OwnerID == "" || d.OwnerID == "default") {
				keys = append(keys, d.AgentKey)
			}
		}
		f.VisibleKeys = keys
	}
	defs, err := s.uc.ListDefs(ctx, f)
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := make([]*v1.AgentDef, 0, len(defs))
	for i := range defs {
		out = append(out, toAgentDef(&defs[i]))
	}
	return &v1.ListAgentDefsReply{Agents: out, Total: int64(len(out))}, nil
}

func (s *AgentFactoryService) CreateAgentDef(ctx context.Context, req *v1.AgentInput) (*v1.AgentDef, error) {
	def, err := s.uc.CreateDef(ctx, agentInputFromProto(req))
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := toAgentDef(def)
	if err := s.registerAgentResource(ctx, out); err != nil {
		// 回滚：登记失败等价于「Agent 创建失败」，不能留下不可管理的孤儿
		_ = s.uc.DeleteDef(ctx, def.ID)
		return nil, kerrors.InternalServer("AGENT_REGISTER_FAILED", fmt.Sprintf("登记 Agent 资源授权失败: %v", err))
	}
	return out, nil
}

func (s *AgentFactoryService) CreateAgentByLLM(ctx context.Context, req *v1.CreateAgentByLLMRequest) (*v1.CreateAgentByLLMReply, error) {
	def, raw, err := s.uc.Factory().CreateByLLM(ctx, req.GetRequirement())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := toAgentDef(def)
	if err := s.registerAgentResource(ctx, out); err != nil {
		_ = s.uc.DeleteDef(ctx, def.ID)
		return nil, kerrors.InternalServer("AGENT_REGISTER_FAILED", fmt.Sprintf("登记 Agent 资源授权失败: %v", err))
	}
	return &v1.CreateAgentByLLMReply{Agent: out, RawOutput: raw}, nil
}

func (s *AgentFactoryService) SearchAgentDefs(ctx context.Context, req *v1.SearchAgentDefsRequest) (*v1.SearchAgentDefsReply, error) {
	hits, err := s.uc.SearchDefs(ctx, req.GetQuery(), int(req.GetLimit()))
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := make([]*v1.AgentDefHit, 0, len(hits))
	for i := range hits {
		out = append(out, &v1.AgentDefHit{
			Agent:  toAgentDef(&hits[i].Agent),
			Score:  hits[i].Score,
			Source: hits[i].Source,
		})
	}
	return &v1.SearchAgentDefsReply{Hits: out}, nil
}

func (s *AgentFactoryService) SyncAgentVectors(ctx context.Context, _ *v1.SyncAgentVectorsRequest) (*v1.SyncAgentVectorsReply, error) {
	// 全量重建向量索引：一次调用会扫全库并写 Milvus，属运维动作
	if err := requireAdmin(ctx, "agentfactory.vectors.sync"); err != nil {
		return nil, err
	}
	n, err := s.uc.SyncAllVectors(ctx)
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return &v1.SyncAgentVectorsReply{Synced: int32(n)}, nil
}

func (s *AgentFactoryService) GetAgentDef(ctx context.Context, req *v1.GetAgentDefRequest) (*v1.AgentDef, error) {
	def, err := s.uc.GetDef(ctx, req.GetId())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	if err := s.requireAgentPermission(ctx, def.AgentKey, resource.ActionRead); err != nil {
		return nil, err
	}
	return toAgentDef(def), nil
}

func (s *AgentFactoryService) UpdateAgentDef(ctx context.Context, req *v1.UpdateAgentDefRequest) (*v1.AgentDef, error) {
	if req.GetInput() == nil {
		return nil, badRequest("input 必填")
	}
	old, err := s.uc.GetDef(ctx, req.GetId())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	if err := s.requireAgentPermission(ctx, old.AgentKey, resource.ActionUpdate); err != nil {
		return nil, err
	}
	// 已登记资源的 agent_key 是授权锚点（资源 ID = agent:<key>，共享授权也挂在它上面），
	// 改名会让所有共享授权与运行时判权失配，和 resource 模型「归属/租户不可改」同理，禁止改名。
	if newKey := strings.TrimSpace(req.GetInput().GetAgentKey()); newKey != "" && newKey != old.AgentKey {
		if registered, rerr := s.resUC.Registered(ctx, agentResourceID(old.AgentKey)); rerr == nil && registered {
			return nil, kerrors.BadRequest("AGENT_KEY_IMMUTABLE", "已登记的 Agent 不允许修改标识（agent_key 是共享授权的锚点）")
		}
	}
	def, err := s.uc.UpdateDef(ctx, req.GetId(), agentInputFromProto(req.GetInput()))
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return toAgentDef(def), nil
}

func (s *AgentFactoryService) DeleteAgentDef(ctx context.Context, req *v1.DeleteAgentDefRequest) (*v1.DeleteAgentDefReply, error) {
	def, err := s.uc.GetDef(ctx, req.GetId())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	// 归属人（或被显式授予 delete/manage_permission）可删；未登记的历史 Agent 需管理员。
	if err := s.requireAgentPermission(ctx, def.AgentKey, resource.ActionDelete); err != nil {
		return nil, err
	}
	if err := s.resUC.Delete(ctx, principal.From(ctx), agentResourceID(def.AgentKey)); err != nil && !errors.Is(err, resource.ErrNotFound) {
		return nil, mapAgentFactoryErr(err)
	}
	if err := s.uc.DeleteDef(ctx, req.GetId()); err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return &v1.DeleteAgentDefReply{Id: req.GetId()}, nil
}

func (s *AgentFactoryService) ToggleAgentDef(ctx context.Context, req *v1.ToggleAgentDefRequest) (*v1.AgentDef, error) {
	old, err := s.uc.GetDef(ctx, req.GetId())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	// 启停会影响所有使用者：归属人 / update 授权者可以启停，普通可见者不行
	if err := s.requireAgentPermission(ctx, old.AgentKey, resource.ActionUpdate); err != nil {
		return nil, err
	}
	def, err := s.uc.ToggleDef(ctx, req.GetId(), req.GetEnabled())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return toAgentDef(def), nil
}

// ———— 任务 ————

func (s *AgentFactoryService) SubmitTask(ctx context.Context, req *v1.SubmitTaskRequest) (*v1.AgentTask, error) {
	// 入口判权：未获共享授权的用户不能提交任务（运行时还有二次授权兜底）。
	key := strings.TrimSpace(req.GetAgentKey())
	if key == "" && req.GetAgentDefId() > 0 {
		if def, derr := s.uc.GetDef(ctx, req.GetAgentDefId()); derr == nil {
			key = def.AgentKey
		}
	}
	if key != "" {
		if err := s.requireAgentPermission(ctx, key, resource.ActionExecute); err != nil {
			return nil, err
		}
	}
	task, err := s.uc.SubmitTask(ctx, agentfactory.TaskInput{
		AgentDefID: req.GetAgentDefId(),
		AgentKey:   req.GetAgentKey(),
		Input:      req.GetInput(),
	})
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return toAgentTask(task), nil
}

func (s *AgentFactoryService) GetTaskStats(ctx context.Context, _ *v1.GetTaskStatsRequest) (*v1.TaskStats, error) {
	st, err := s.uc.Stats(ctx)
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return &v1.TaskStats{
		Tasks:     st.Tasks,
		Pending:   st.Pending,
		Running:   st.Running,
		Succeeded: st.Succeeded,
		Failed:    st.Failed,
		Canceled:  st.Canceled,
	}, nil
}

// ensureTaskOwned 任务归属校验：不属于当前用户的返回 403。
// 详情 / 取消 / 重试 / 事件流都走这里，避免知道任务 ID 就能看他人链路或终止他人任务。
func (s *AgentFactoryService) ensureTaskOwned(ctx context.Context, id uint64) (*agentfactory.Task, error) {
	t, err := s.uc.GetTask(ctx, id)
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	if err := ensureOwned(ctx, t.UserID, "任务"); err != nil {
		return nil, err
	}
	return t, nil
}

func (s *AgentFactoryService) ListTasks(ctx context.Context, req *v1.ListTasksRequest) (*v1.ListTasksReply, error) {
	tasks, err := s.uc.ListTasks(ctx, agentfactory.TaskFilter{
		AgentDefID:   req.GetAgentDefId(),
		AgentKey:     req.GetAgentKey(),
		Status:       req.GetStatus(),
		Keyword:      req.GetKeyword(),
		ParentTaskID: req.GetParentTaskId(),
		RootOnly:     req.GetRootOnly(),
		ConvID:       req.GetConvId(),
		TenantID:     identity.TenantID(ctx), // 租户内可见（跨租户同 user_id 也不可见）
		UserID:       scopeUser(ctx),         // 任务中心只列当前用户的任务
		Limit:        int(req.GetLimit()),
	})
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := make([]*v1.AgentTask, 0, len(tasks))
	for i := range tasks {
		out = append(out, toAgentTask(&tasks[i]))
	}
	return &v1.ListTasksReply{Tasks: out, Total: int64(len(out))}, nil
}

func (s *AgentFactoryService) GetTask(ctx context.Context, req *v1.GetTaskRequest) (*v1.AgentTask, error) {
	t, err := s.ensureTaskOwned(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	return toAgentTask(t), nil
}

func (s *AgentFactoryService) CancelTask(ctx context.Context, req *v1.CancelTaskRequest) (*v1.AgentTask, error) {
	if _, err := s.ensureTaskOwned(ctx, req.GetId()); err != nil {
		return nil, err
	}
	t, err := s.uc.CancelTask(ctx, req.GetId())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return toAgentTask(t), nil
}

func (s *AgentFactoryService) RetryTask(ctx context.Context, req *v1.RetryTaskRequest) (*v1.AgentTask, error) {
	if _, err := s.ensureTaskOwned(ctx, req.GetId()); err != nil {
		return nil, err
	}
	t, err := s.uc.RetryTask(ctx, req.GetId())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return toAgentTask(t), nil
}

func (s *AgentFactoryService) ApproveTask(ctx context.Context, req *v1.ApproveTaskRequest) (*v1.AgentTask, error) {
	// 审批是「独立审批人」的职责：管理员可跨用户审批；非管理员只能看到自己的任务，
	// 且高风险操作不能自批（四眼原则在 biz 层强制，这里只做可见范围）。
	if identity.AdminAllowed(ctx) {
		if _, err := s.uc.GetTask(ctx, req.GetId()); err != nil {
			return nil, mapAgentFactoryErr(err)
		}
	} else if _, err := s.ensureTaskOwned(ctx, req.GetId()); err != nil {
		return nil, err
	}
	decision := strings.ToLower(strings.TrimSpace(req.GetDecision()))
	if decision != "approve" && decision != "reject" {
		return nil, fmt.Errorf("decision 仅支持 approve / reject")
	}
	t, err := s.uc.ApproveTask(ctx, req.GetId(), decision, req.GetNote())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return toAgentTask(t), nil
}

func (s *AgentFactoryService) ListTaskEvents(ctx context.Context, req *v1.ListTaskEventsRequest) (*v1.ListTaskEventsReply, error) {
	if _, err := s.ensureTaskOwned(ctx, req.GetId()); err != nil {
		return nil, err
	}
	events, err := s.uc.TaskEvents(ctx, req.GetId(), int(req.GetLimit()))
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := make([]*v1.TaskEvent, 0, len(events))
	for _, e := range events {
		out = append(out, &v1.TaskEvent{
			Id:        e.ID,
			TaskId:    e.TaskID,
			Turn:      int32(e.Turn),
			Type:      e.Type,
			Payload:   e.Payload,
			CreatedAt: formatTS(e.CreatedAt),
		})
	}
	return &v1.ListTaskEventsReply{Events: out}, nil
}

// ———— DO ↔ 消息转换 ————

func toAgentDef(d *agentfactory.AgentDef) *v1.AgentDef {
	if d == nil {
		return nil
	}
	return &v1.AgentDef{
		Id:                   d.ID,
		AgentKey:             d.AgentKey,
		Name:                 d.Name,
		Description:          d.Description,
		System:               d.System,
		LlmModel:             d.LLMModel,
		LlmSource:            d.LLMSource,
		GraphType:            d.GraphType,
		AutoCompose:          d.AutoCompose,
		RequireApproval:      d.RequireApproval,
		ApprovalTimeoutHours: int32(d.ApprovalTimeoutHours),
		RiskPauseLevel:       d.RiskPauseLevel,
		Capabilities:         d.Capabilities,
		Middlewares:          d.Middlewares,
		MaxTurns:             int32(d.MaxTurns),
		Sandbox:              d.Sandbox,
		Source:               d.Source,
		Version:              int32(d.Version),
		Enabled:              d.Enabled,
		Vectorized:           d.Vectorized,
		CreatedAt:            formatTS(d.CreatedAt),
		UpdatedAt:            formatTS(d.UpdatedAt),
		Role:                 d.Role,
		Orchestration:        d.Orchestration,
		Members:              d.Members,
		SupervisorKey:        d.SupervisorKey,
		SupervisionScope:     d.SupervisionScope,
		RiskAgentKey:         d.RiskAgentKey,
		AutoRun:              d.AutoRun,
		CronExpr:             d.CronExpr,
		CronInput:            d.CronInput,
		NextRunAt:            formatTS(d.NextRunAt),
		LastRunAt:            formatTS(d.LastRunAt),
		Flow:                 d.Flow,
		OwnerId:              d.OwnerID,
		TenantId:             d.TenantID,
	}
}

func agentInputFromProto(in *v1.AgentInput) agentfactory.AgentInput {
	if in == nil {
		return agentfactory.AgentInput{}
	}
	return agentfactory.AgentInput{
		AgentKey:             in.GetAgentKey(),
		Name:                 in.GetName(),
		Description:          in.GetDescription(),
		System:               in.GetSystem(),
		LLMModel:             in.GetLlmModel(),
		LLMSource:            in.GetLlmSource(),
		GraphType:            in.GetGraphType(),
		AutoCompose:          in.GetAutoCompose(),
		RequireApproval:      in.GetRequireApproval(),
		ApprovalTimeoutHours: int(in.GetApprovalTimeoutHours()),
		RiskPauseLevel:       in.GetRiskPauseLevel(),
		Capabilities:         in.GetCapabilities(),
		Middlewares:          in.GetMiddlewares(),
		MaxTurns:             int(in.GetMaxTurns()),
		Sandbox:              in.GetSandbox(),
		Role:                 in.GetRole(),
		Orchestration:        in.GetOrchestration(),
		Members:              in.GetMembers(),
		SupervisorKey:        in.GetSupervisorKey(),
		SupervisionScope:     in.GetSupervisionScope(),
		RiskAgentKey:         in.GetRiskAgentKey(),
		AutoRun:              in.GetAutoRun(),
		CronExpr:             in.GetCronExpr(),
		CronInput:            in.GetCronInput(),
		Flow:                 in.GetFlow(),
	}
}

func toAgentTask(t *agentfactory.Task) *v1.AgentTask {
	if t == nil {
		return nil
	}
	return &v1.AgentTask{
		Id:           t.ID,
		AgentDefId:   t.AgentDefID,
		AgentKey:     t.AgentKey,
		Title:        t.Title,
		Input:        t.Input,
		Status:       t.Status,
		Progress:     int32(t.Progress),
		Result:       t.Result,
		ErrorMsg:     t.ErrorMsg,
		ParentTaskId: t.ParentTaskID,
		Depth:        int32(t.Depth),
		CreatedAt:    formatTS(t.CreatedAt),
		StartedAt:    formatTS(t.StartedAt),
		FinishedAt:   formatTS(t.FinishedAt),
		Archived:     t.Archived,
		ConvId:       t.ConvID,
		UserId:       t.UserID,
		SnapshotId:   t.SnapshotID,
		TraceId:      t.TraceID,
		// DelegatedCaps 是 nil/空 有区别的三态：nil = 未受限（按 Agent 自身配置跑），
		// 空切片 = 已被上游收紧到「什么都不许」。proto3 的 repeated 表达不了前者，
		// 所以另用一个布尔带出「是否受限」。
		DelegatedCaps:       t.DelegatedCaps,
		DelegatedRestricted: t.DelegatedCaps != nil,
	}
}
