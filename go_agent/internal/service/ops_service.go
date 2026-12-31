package service

// 执行链路运维面（V2）：执行体 / 租约 / 死信 / 任务执行视图 / 配置快照。
//
// 本文件是 api/ops/v1/ops.proto 的服务端实现。除任务详情按租户归属校验外，
// 其余接口都是运维视角（主机名与实例拓扑），仅管理员或认证关闭的开发态可访问：
// 准入判断收敛在 requireOperator。
//
// 链路追踪 /api/v2/traces* 见 trace_service.go（api/trace/v1/trace.proto）。

import (
	"context"

	opsv1 "go_agent/api/ops/v1"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/pkg/principal"
)

// OpsService 执行链路运维面。
type OpsService struct {
	opsv1.UnimplementedOpsServiceServer

	taskUC *agentfactory.UseCase
}

var (
	_ opsv1.OpsServiceHTTPServer = (*OpsService)(nil)
	_ opsv1.OpsServiceServer     = (*OpsService)(nil)
)

// NewOpsService 创建执行链路运维服务
func NewOpsService(taskUC *agentfactory.UseCase) *OpsService {
	return &OpsService{taskUC: taskUC}
}

// ListWorkers 执行体列表。
func (s *OpsService) ListWorkers(ctx context.Context, _ *opsv1.ListWorkersRequest) (*opsv1.WorkersReply, error) {
	if err := requireOperator(ctx); err != nil {
		return nil, err
	}
	list, err := s.taskUC.ListWorkers(ctx)
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := &opsv1.WorkersReply{Workers: make([]*opsv1.Worker, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		if list[i].Alive && list[i].Status == agentfactory.WorkerOnline {
			out.Online++
		}
		out.Workers = append(out.Workers, toWorker(&list[i]))
	}
	return out, nil
}

// ListLeases 运行中任务的租约视图。
func (s *OpsService) ListLeases(ctx context.Context, req *opsv1.ListLeasesRequest) (*opsv1.TaskLeasesReply, error) {
	p := principal.From(ctx)
	if err := requireOperator(ctx); err != nil {
		return nil, err
	}
	tasks, err := s.taskUC.ListTasks(ctx, agentfactory.TaskFilter{
		Status:   agentfactory.TaskRunning,
		TenantID: p.TenantID,
		Limit:    limitOrDefault(req.GetLimit(), 50),
	})
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := &opsv1.TaskLeasesReply{Leases: make([]*opsv1.LeaseView, 0, len(tasks)), Total: int32(len(tasks))}
	for i := range tasks {
		out.Leases = append(out.Leases, toLeaseView(&tasks[i]))
	}
	return out, nil
}

// ListDeadLetters 重试次数用尽仍失败的任务。
func (s *OpsService) ListDeadLetters(ctx context.Context, req *opsv1.ListDeadLettersRequest) (*opsv1.DeadLettersReply, error) {
	p := principal.From(ctx)
	if err := requireOperator(ctx); err != nil {
		return nil, err
	}
	list, err := s.taskUC.ListDeadLetters(ctx, p.TenantID, limitOrDefault(req.GetLimit(), 50))
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := &opsv1.DeadLettersReply{Tasks: make([]*opsv1.Task, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		out.Tasks = append(out.Tasks, toOpsTask(&list[i]))
	}
	return out, nil
}

// GetTaskDetail 任务执行视图（租户隔离）。
func (s *OpsService) GetTaskDetail(ctx context.Context, req *opsv1.GetTaskDetailRequest) (*opsv1.TaskDetailReply, error) {
	p := principal.From(ctx)
	id, err := parsePositiveUint(req.GetId())
	if err != nil {
		return nil, badRequest("id 必须是正整数")
	}
	t, err := s.taskUC.GetTask(ctx, id)
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	if t.TenantID != "" && t.TenantID != p.TenantID && !p.Admin {
		return nil, notFound("任务不存在")
	}
	return &opsv1.TaskDetailReply{
		TaskId:        t.ID,
		AgentKey:      t.AgentKey,
		Status:        t.Status,
		SnapshotId:    t.SnapshotID,
		DelegatedCaps: t.DelegatedCaps,
		Depth:         int32(t.Depth),
		ParentTaskId:  t.ParentTaskID,
		Attempt:       int32(t.Attempt),
		TraceId:       t.TraceID,
	}, nil
}

// ListAgentSnapshots Agent 配置快照列表。
func (s *OpsService) ListAgentSnapshots(ctx context.Context, req *opsv1.ListAgentSnapshotsRequest) (*opsv1.AgentSnapshotsReply, error) {
	agentID, err := parsePositiveUint(req.GetAgentId())
	if err != nil {
		return nil, badRequest("agent_id 必须是正整数")
	}
	list, err := s.taskUC.Snapshots(ctx, agentID, limitOrDefault(req.GetLimit(), 20))
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	out := &opsv1.AgentSnapshotsReply{Snapshots: make([]*opsv1.AgentSnapshot, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		out.Snapshots = append(out.Snapshots, toSnapshot(&list[i]))
	}
	return out, nil
}

// PublishAgentSnapshot 为指定 Agent 生成并发布新快照。
func (s *OpsService) PublishAgentSnapshot(ctx context.Context, req *opsv1.PublishAgentSnapshotRequest) (*opsv1.AgentSnapshot, error) {
	if err := requireOperator(ctx); err != nil {
		return nil, err
	}
	snap, err := s.taskUC.PublishSnapshot(ctx, req.GetAgentId())
	if err != nil {
		return nil, mapAgentFactoryErr(err)
	}
	return toSnapshot(snap), nil
}
