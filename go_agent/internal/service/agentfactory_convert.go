package service

// AgentFactory 领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运，权限/状态校验留在 agentfactory_service.go。

import (
	v1 "go_agent/api/agentfactory/v1"
	"go_agent/internal/biz/agentfactory"
)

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
		CreatedAt:            formatTime(d.CreatedAt),
		UpdatedAt:            formatTime(d.UpdatedAt),
		Role:                 d.Role,
		Orchestration:        d.Orchestration,
		Members:              d.Members,
		SupervisorKey:        d.SupervisorKey,
		SupervisionScope:     d.SupervisionScope,
		RiskAgentKey:         d.RiskAgentKey,
		AutoRun:              d.AutoRun,
		CronExpr:             d.CronExpr,
		CronInput:            d.CronInput,
		NextRunAt:            formatTime(d.NextRunAt),
		LastRunAt:            formatTime(d.LastRunAt),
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
		CreatedAt:    formatTime(t.CreatedAt),
		StartedAt:    formatTime(t.StartedAt),
		FinishedAt:   formatTime(t.FinishedAt),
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

func toTaskEvent(e *agentfactory.TaskEvent) *v1.TaskEvent {
	if e == nil {
		return nil
	}
	return &v1.TaskEvent{
		Id:        e.ID,
		TaskId:    e.TaskID,
		Turn:      int32(e.Turn),
		Type:      e.Type,
		Payload:   e.Payload,
		CreatedAt: formatTime(e.CreatedAt),
	}
}
