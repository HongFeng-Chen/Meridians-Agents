package service

// 链路追踪查询面：/api/v2/traces 与 /api/v2/traces/detail 的传输适配。
//
// 参数校验、任务归属校验与运维准入都收敛在这里；路由由
// api/trace/v1/trace.proto 的 google.api.http 注解生成，不再手写。

import (
	"context"
	"strconv"
	"strings"

	tracev1 "go_agent/api/trace/v1"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/pkg/principal"
	"go_agent/internal/pkg/trace"
)

// TraceService 链路追踪查询服务。
type TraceService struct {
	tracev1.UnimplementedTraceServiceServer
	taskUC *agentfactory.UseCase
}

var (
	_ tracev1.TraceServiceHTTPServer = (*TraceService)(nil)
	_ tracev1.TraceServiceServer     = (*TraceService)(nil)
)

// NewTraceService 创建链路追踪查询服务
func NewTraceService(taskUC *agentfactory.UseCase) *TraceService {
	return &TraceService{taskUC: taskUC}
}

// ListTraces 查询 trace 列表。
//
// 指定 task_id 时按任务归属校验（与 /tasks/detail 同口径）；
// 不指定等于浏览全局链路，属运维视角（requireOperator）。
// 追踪未启用不是错误：返回 enabled=false，前端优雅降级。
func (s *TraceService) ListTraces(ctx context.Context, req *tracev1.ListTracesRequest) (*tracev1.ListTracesReply, error) {
	store := trace.StoreOf()
	if store == nil {
		return &tracev1.ListTracesReply{Enabled: false}, nil
	}
	f := trace.SpanFilter{
		TaskID: strings.TrimSpace(req.GetTaskId()),
		Name:   strings.TrimSpace(req.GetName()),
		Limit:  limitOrDefault(req.GetLimit(), 20),
	}
	if f.TaskID != "" {
		id, err := parsePositiveUint(f.TaskID)
		if err != nil {
			return nil, badRequest("task_id 必须是正整数")
		}
		t, terr := s.taskUC.GetTask(ctx, id)
		if terr != nil {
			return nil, mapAgentFactoryErr(terr)
		}
		p := principal.From(ctx)
		if t.TenantID != "" && t.TenantID != p.TenantID && !p.Admin {
			return nil, notFound("任务不存在")
		}
		// 统一成任务行上的 ID 形态（避免 "0042" 这类等价写法查不到）
		f.TaskID = strconv.FormatUint(t.ID, 10)
	} else if err := requireOperator(ctx); err != nil {
		return nil, err
	}
	list := store.List(f)
	out := &tracev1.ListTracesReply{
		Enabled: true,
		Traces:  make([]*tracev1.Trace, 0, len(list)),
		Total:   int32(len(list)),
		Stats:   toTraceStats(store.Stats()),
	}
	for i := range list {
		out.Traces = append(out.Traces, toProtoTrace(&list[i]))
	}
	return out, nil
}

// GetTrace 按 traceID 精确取单条 trace。
//
// 有任务归属的 trace 要过租户校验；无 task_id 的（例如评测运行）走运维权限。
func (s *TraceService) GetTrace(ctx context.Context, req *tracev1.GetTraceRequest) (*tracev1.Trace, error) {
	store := trace.StoreOf()
	if store == nil {
		return nil, notFound("链路追踪未启用")
	}
	traceID := strings.TrimSpace(req.GetTraceId())
	if traceID == "" {
		return nil, badRequest("trace_id 必填")
	}
	tr, ok := store.Get(traceID)
	if !ok {
		return nil, notFound("trace 不存在或已被环形缓冲淘汰")
	}
	if tr.TaskID != "" {
		id, err := parsePositiveUint(tr.TaskID)
		if err != nil {
			// 非数字 task_id 无法归属到任务行，按运维视角处理
			if oerr := requireOperator(ctx); oerr != nil {
				return nil, oerr
			}
			return toProtoTrace(tr), nil
		}
		t, terr := s.taskUC.GetTask(ctx, id)
		if terr != nil {
			// 任务不存在或查询失败时不放行，避免已删除任务/跨租户 trace 泄露
			return nil, notFound("trace 不存在")
		}
		p := principal.From(ctx)
		if t.TenantID != "" && t.TenantID != p.TenantID && !p.Admin {
			return nil, notFound("trace 不存在")
		}
		return toProtoTrace(tr), nil
	}
	if err := requireOperator(ctx); err != nil {
		return nil, err
	}
	return toProtoTrace(tr), nil
}
