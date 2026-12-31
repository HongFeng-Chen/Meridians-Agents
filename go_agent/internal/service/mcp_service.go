package service

// MCP 服务与工具管理面。
//
// 实现 api/mcp/v1/mcp.proto：服务 CRUD、连接/断开/探活、工具同步、
// 工具启停与调用、语义召回、运行时 http.Client 覆盖。规则全部在 internal/biz/mcp。

import (
	"context"
	"strings"

	v1 "go_agent/api/mcp/v1"
	"go_agent/internal/biz/audit"
	"go_agent/internal/biz/mcp"
	"go_agent/internal/pkg/principal"
)

// MCPService MCP 管理面
type MCPService struct {
	v1.UnimplementedMCPServiceServer

	uc *mcp.UseCase
}

var (
	_ v1.MCPServiceHTTPServer = (*MCPService)(nil)
	_ v1.MCPServiceServer     = (*MCPService)(nil)
)

// NewMCPService 创建 MCP 服务
func NewMCPService(uc *mcp.UseCase) *MCPService { return &MCPService{uc: uc} }

// GetMCPStats 规模统计。
func (s *MCPService) GetMCPStats(ctx context.Context, _ *v1.GetMCPStatsRequest) (*v1.MCPStats, error) {
	st, err := s.uc.Stats(ctx)
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return &v1.MCPStats{
		Servers:        st.Servers,
		EnabledServers: st.EnabledServers,
		Running:        st.Running,
		Tools:          st.Tools,
		EnabledTools:   st.EnabledTools,
		Vectorized:     st.Vectorized,
		Namespaces:     st.Namespaces,
	}, nil
}

// ListMCPNamespaces 命名空间清单。
func (s *MCPService) ListMCPNamespaces(ctx context.Context, _ *v1.ListMCPNamespacesRequest) (*v1.ListMCPNamespacesReply, error) {
	list, err := s.uc.Namespaces(ctx)
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return &v1.ListMCPNamespacesReply{Namespaces: list}, nil
}

// ListMCPServers 服务列表。
func (s *MCPService) ListMCPServers(ctx context.Context, req *v1.ListMCPServersRequest) (*v1.ListMCPServersReply, error) {
	list, err := s.uc.ListServers(ctx, mcp.ServerFilter{
		Keyword:   req.GetQ(),
		Namespace: req.GetNamespace(),
		Transport: req.GetTransport(),
		Enabled:   parseBoolFilter(req.GetEnabled()),
		Limit:     int(req.GetLimit()),
	})
	if err != nil {
		return nil, mapMCPErr(err)
	}
	out := &v1.ListMCPServersReply{Servers: make([]*v1.MCPServer, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		out.Servers = append(out.Servers, toMCPServer(&list[i], false))
	}
	return out, nil
}

// CreateMCPServer 新增服务。
func (s *MCPService) CreateMCPServer(ctx context.Context, req *v1.CreateMCPServerRequest) (*v1.MCPServer, error) {
	if err := requireAdmin(ctx, "mcp.server.create"); err != nil {
		return nil, err
	}
	in, err := serverInput(req.GetName(), req.GetNamespace(), req.GetTransport(), req.GetDescription(),
		req.GetEndpoint(), req.GetHeaders(), req.GetCommand(), req.GetArgs(), req.GetEnv(),
		req.GetHealthCheckInterval(), req.GetEnabled(), req.GetProxyConfig())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	// 新建时掩码等于没填：不允许把 ****** 当成真实凭证存进去
	in.Headers = mcp.MergeMaskedHeaders(in.Headers, nil)
	in.Env = mcp.MergeMaskedHeaders(in.Env, nil)
	in.ProxyConfig = mcp.MergeMaskedProxyConfig(in.ProxyConfig, "")
	sv, err := s.uc.CreateServer(ctx, in)
	if err != nil {
		return nil, mapMCPErr(err)
	}
	// 代理模式：创建即尝试解析文档并同步工具（失败不阻塞创建，状态里能看到原因）
	return toMCPServer(s.syncProxyTools(ctx, sv), true), nil
}

// UpdateMCPServer 更新服务。
func (s *MCPService) UpdateMCPServer(ctx context.Context, req *v1.UpdateMCPServerRequest) (*v1.MCPServer, error) {
	if err := requireAdmin(ctx, "mcp.server.update"); err != nil {
		return nil, err
	}
	old, err := s.uc.GetServer(ctx, req.GetId())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	in, err := serverInput(req.GetName(), req.GetNamespace(), req.GetTransport(), req.GetDescription(),
		req.GetEndpoint(), req.GetHeaders(), req.GetCommand(), req.GetArgs(), req.GetEnv(),
		req.GetHealthCheckInterval(), req.GetEnabled(), req.GetProxyConfig())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	// 读接口回的是掩码，写回时按「掩码 = 保持原值」还原：
	// 否则用户只改个名字保存一次，Authorization 就被 ****** 覆盖了（凭证被悄悄清空）
	in.Headers = mcp.MergeMaskedHeaders(in.Headers, old.Headers)
	in.Env = mcp.MergeMaskedHeaders(in.Env, old.Env)
	in.ProxyConfig = mcp.MergeMaskedProxyConfig(in.ProxyConfig, old.ProxyConfig)
	sv, err := s.uc.UpdateServer(ctx, req.GetId(), in)
	if err != nil {
		return nil, mapMCPErr(err)
	}
	// 代理模式：配置变更后重新解析（旧的 route 映射可能已失效）
	return toMCPServer(s.syncProxyTools(ctx, sv), true), nil
}

// syncProxyTools 代理模式：配置落库后重新解析接口文档并刷新工具清单。
// 解析失败不阻塞保存——错误会记进服务状态，重新读取后一并返回给前端。
func (s *MCPService) syncProxyTools(ctx context.Context, sv *mcp.Server) *mcp.Server {
	if sv.Transport != mcp.TransportProxy {
		return sv
	}
	_, _ = s.uc.SyncTools(ctx, sv.ID)
	if latest, err := s.uc.GetServer(ctx, sv.ID); err == nil {
		return latest
	}
	return sv
}

// GetMCPServer 服务详情（含工具）。
func (s *MCPService) GetMCPServer(ctx context.Context, req *v1.GetMCPServerRequest) (*v1.MCPServer, error) {
	sv, err := s.uc.GetServer(ctx, req.GetId())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return toMCPServer(sv, true), nil
}

// DeleteMCPServer 删除服务。
func (s *MCPService) DeleteMCPServer(ctx context.Context, req *v1.DeleteMCPServerRequest) (*v1.DeleteMCPServerReply, error) {
	if err := requireAdmin(ctx, "mcp.server.delete"); err != nil {
		return nil, err
	}
	if err := s.uc.DeleteServer(ctx, req.GetId()); err != nil {
		return nil, mapMCPErr(err)
	}
	return &v1.DeleteMCPServerReply{Id: req.GetId(), Deleted: true}, nil
}

// ToggleMCPServer 启停服务。
func (s *MCPService) ToggleMCPServer(ctx context.Context, req *v1.ToggleMCPServerRequest) (*v1.MCPServer, error) {
	if err := requireAdmin(ctx, "mcp.server.toggle"); err != nil {
		return nil, err
	}
	sv, err := s.uc.SetServerEnabled(ctx, req.GetId(), req.GetEnabled())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return toMCPServer(sv, true), nil
}

// ConnectMCPServer 建立连接。
func (s *MCPService) ConnectMCPServer(ctx context.Context, req *v1.ConnectMCPServerRequest) (*v1.MCPStatus, error) {
	if err := requireAdmin(ctx, "mcp.server.connect"); err != nil {
		return nil, err
	}
	st, err := s.uc.ConnectServer(ctx, req.GetId())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return toMCPStatus(st), nil
}

// DisconnectMCPServer 断开连接。
func (s *MCPService) DisconnectMCPServer(ctx context.Context, req *v1.DisconnectMCPServerRequest) (*v1.MCPStatus, error) {
	if err := requireAdmin(ctx, "mcp.server.disconnect"); err != nil {
		return nil, err
	}
	st, err := s.uc.DisconnectServer(ctx, req.GetId())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return toMCPStatus(st), nil
}

// PingMCPServer 探活。
func (s *MCPService) PingMCPServer(ctx context.Context, req *v1.PingMCPServerRequest) (*v1.MCPStatus, error) {
	if err := requireAdmin(ctx, "mcp.server.ping"); err != nil {
		return nil, err
	}
	st, err := s.uc.PingServer(ctx, req.GetId())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return toMCPStatus(st), nil
}

// SyncMCPServer 同步工具清单。
func (s *MCPService) SyncMCPServer(ctx context.Context, req *v1.SyncMCPServerRequest) (*v1.SyncMCPServerReply, error) {
	if err := requireAdmin(ctx, "mcp.server.sync"); err != nil {
		return nil, err
	}
	res, err := s.uc.SyncTools(ctx, req.GetId())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return &v1.SyncMCPServerReply{Result: toSyncResult(*res)}, nil
}

// SyncAllMCPServers 同步全部启用服务。
func (s *MCPService) SyncAllMCPServers(ctx context.Context, _ *v1.SyncAllMCPServersRequest) (*v1.SyncAllMCPServersReply, error) {
	if err := requireAdmin(ctx, "mcp.server.sync_all"); err != nil {
		return nil, err
	}
	list, err := s.uc.SyncAll(ctx)
	if err != nil {
		return nil, mapMCPErr(err)
	}
	out := &v1.SyncAllMCPServersReply{Results: make([]*v1.SyncResult, 0, len(list))}
	for _, r := range list {
		out.Results = append(out.Results, toSyncResult(r))
	}
	return out, nil
}

// SetMCPClient 运行时替换 http.Client 参数。
func (s *MCPService) SetMCPClient(ctx context.Context, req *v1.SetMCPClientRequest) (*v1.MCPStatus, error) {
	if err := requireAdmin(ctx, "mcp.client.set"); err != nil {
		return nil, err
	}
	opts := mcp.ClientOptions{}
	if c := req.GetClient(); c != nil {
		opts = mcp.ClientOptions{
			TimeoutSec:  int(c.GetTimeoutSeconds()),
			ProxyURL:    strings.TrimSpace(c.GetProxyUrl()),
			InsecureTLS: c.GetInsecureTls(),
		}
	}
	st, err := s.uc.SetClientOptions(ctx, req.GetId(), opts)
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return toMCPStatus(st), nil
}

// ListMCPTools 工具列表。
func (s *MCPService) ListMCPTools(ctx context.Context, req *v1.ListMCPToolsRequest) (*v1.ListMCPToolsReply, error) {
	// 资源级可见性：普通用户只能检索自己添加或被共享的服务的工具；
	// 管理员保持全量视角（管理面需要看所有服务）。运行时判权在 CallTool 收口。
	p := principal.From(ctx)
	list, err := s.uc.ListTools(ctx, mcp.ToolFilter{
		ServerID:       req.GetMcpServerId(),
		Namespace:      req.GetNamespace(),
		Keyword:        req.GetQ(),
		Enabled:        parseBoolFilter(req.GetEnabled()),
		Vectorized:     parseBoolFilter(req.GetVectorized()),
		Limit:          int(req.GetLimit()),
		OnlyAccessible: p == nil || !p.Admin,
	})
	if err != nil {
		return nil, mapMCPErr(err)
	}
	out := &v1.ListMCPToolsReply{Tools: make([]*v1.MCPTool, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		out.Tools = append(out.Tools, toMCPTool(&list[i]))
	}
	return out, nil
}

// GetMCPTool 工具详情。
func (s *MCPService) GetMCPTool(ctx context.Context, req *v1.GetMCPToolRequest) (*v1.MCPTool, error) {
	t, err := s.uc.GetTool(ctx, req.GetId())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return toMCPTool(t), nil
}

// ToggleMCPTool 启停工具。
func (s *MCPService) ToggleMCPTool(ctx context.Context, req *v1.ToggleMCPToolRequest) (*v1.MCPTool, error) {
	if err := requireAdmin(ctx, "mcp.tool.toggle"); err != nil {
		return nil, err
	}
	t, err := s.uc.SetToolEnabled(ctx, req.GetId(), req.GetEnabled())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	return toMCPTool(t), nil
}

// UpdateMCPTool 更新工具策略（幂等设置 / 审核设置）。
func (s *MCPService) UpdateMCPTool(ctx context.Context, req *v1.UpdateMCPToolRequest) (*v1.MCPTool, error) {
	if err := requireAdmin(ctx, "mcp.tool.update"); err != nil {
		return nil, err
	}
	t, err := s.uc.UpdateToolPolicy(ctx, req.GetId(), req.GetIdempotent(), req.GetRequireApproval(), req.GetApprovers())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	auditEvent(ctx, "mcp.tool", "mcp.tool.update", map[string]any{
		"tool":             t.UniqueName,
		"idempotent":       t.Idempotent,
		"require_approval": t.RequireApproval,
		"approvers":        t.Approvers,
	})
	return toMCPTool(t), nil
}

// DeleteMCPTool 删除工具。
func (s *MCPService) DeleteMCPTool(ctx context.Context, req *v1.DeleteMCPToolRequest) (*v1.DeleteMCPToolReply, error) {
	if err := requireAdmin(ctx, "mcp.tool.delete"); err != nil {
		return nil, err
	}
	if err := s.uc.DeleteTool(ctx, req.GetId()); err != nil {
		return nil, mapMCPErr(err)
	}
	return &v1.DeleteMCPToolReply{Id: req.GetId(), Deleted: true}, nil
}

// SearchMCPTools 语义召回。
func (s *MCPService) SearchMCPTools(ctx context.Context, req *v1.SearchMCPToolsRequest) (*v1.SearchMCPToolsReply, error) {
	hits, err := s.uc.SearchTools(ctx, req.GetQ(), int(req.GetLimit()), req.GetNamespace())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	out := &v1.SearchMCPToolsReply{Hits: make([]*v1.MCPToolHit, 0, len(hits))}
	for _, h := range hits {
		out.Hits = append(out.Hits, &v1.MCPToolHit{
			Tool:   toMCPTool(&h.Tool),
			Score:  h.Score,
			Source: h.Source,
		})
	}
	return out, nil
}

// CallMCPTool 按 id 调用工具。
func (s *MCPService) CallMCPTool(ctx context.Context, req *v1.CallMCPToolRequest) (*v1.CallMCPToolReply, error) {
	return s.callTool(ctx, req)
}

// CallMCPToolByName 按唯一名调用工具。
func (s *MCPService) CallMCPToolByName(ctx context.Context, req *v1.CallMCPToolRequest) (*v1.CallMCPToolReply, error) {
	return s.callTool(ctx, req)
}

// callTool 两种调用入口共用的执行路径：解析参数 → 风险闸门 → 调用 → 审计。
//
// 调用前过风险闸门（见 tool_approval_service.go）：只读工具直接放行，
// 写操作与高危工具需要一次性审批令牌，避免「调试接口」成为绕过审批的后门。
func (s *MCPService) callTool(ctx context.Context, req *v1.CallMCPToolRequest) (*v1.CallMCPToolReply, error) {
	args, err := parseCallArgs(req.GetArguments())
	if err != nil {
		return nil, err
	}
	t, err := s.guardToolCall(ctx, req.GetId(), req.GetUniqueName(), args)
	if err != nil {
		return nil, err
	}
	res, err := s.uc.CallTool(ctx, req.GetId(), req.GetUniqueName(), args)
	if err != nil {
		auditToolCall(ctx, *t, mcp.ClassifyToolRisk(*t), audit.ResultError, "", err.Error())
		return nil, mapMCPErr(err)
	}
	auditToolCall(ctx, *t, mcp.ClassifyToolRisk(*t), audit.ResultAllowed, "", "")
	return toCallReply(res), nil
}

// PreviewMCPProxySpec 预览 Swagger/OpenAPI 解析结果（保存代理前确认接口清单）。
func (s *MCPService) PreviewMCPProxySpec(ctx context.Context, req *v1.PreviewMCPProxySpecRequest) (*v1.PreviewMCPProxySpecReply, error) {
	if err := requireAdmin(ctx, "mcp.proxy.preview"); err != nil {
		return nil, err
	}
	preview, err := s.uc.PreviewProxy(ctx, req.GetProxyConfig())
	if err != nil {
		return nil, mapMCPErr(err)
	}
	out := &v1.PreviewMCPProxySpecReply{
		BaseUrl:  preview.BaseURL,
		Title:    preview.Title,
		Version:  preview.Version,
		Warnings: preview.Warnings,
	}
	out.Operations = make([]*v1.MCPProxyOperation, 0, len(preview.Ops))
	for _, op := range preview.Ops {
		out.Operations = append(out.Operations, &v1.MCPProxyOperation{
			Name:        op.Name,
			Method:      op.Method,
			Path:        op.Path,
			Summary:     op.Summary,
			Description: op.Description,
			Tags:        op.Tags,
			Deprecated:  op.Deprecated,
			InputSchema: op.InputSchema(),
		})
	}
	return out, nil
}
