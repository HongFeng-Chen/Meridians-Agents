package service

// MCP 领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运与脱敏/掩码调用，业务规则留在 internal/biz/mcp。

import (
	"encoding/json"
	"fmt"
	"strings"

	v1 "go_agent/api/mcp/v1"
	"go_agent/internal/biz/mcp"
)

func serverInput(name, namespace, transport, desc, endpoint string, headers map[string]string,
	command string, args []string, env map[string]string, health int64, enabled, proxyConfig string) (mcp.ServerInput, error) {
	in := mcp.ServerInput{
		Name:                name,
		Namespace:           namespace,
		Transport:           transport,
		Description:         desc,
		Endpoint:            endpoint,
		Headers:             headers,
		Command:             command,
		Args:                args,
		Env:                 env,
		HealthCheckInterval: health,
		Enabled:             parseBoolFilter(enabled),
		ProxyConfig:         proxyConfig,
	}
	return in, nil
}

func toMCPServer(s *mcp.Server, withTools bool) *v1.MCPServer {
	out := &v1.MCPServer{
		Id:          s.ID,
		Name:        s.Name,
		Namespace:   s.EffectiveNamespace(),
		Transport:   s.Transport,
		Enabled:     s.Enabled,
		Description: s.Description,
		Endpoint:    s.Endpoint,
		// 凭证不回显（P1-03）：headers / env 只给键名 + 掩码，代理配置按 JSON 结构打码。
		// 写接口收到掩码值会还原成旧值，所以「表单原样提交」不会抹掉凭证。
		Headers:             mcp.MaskHeaders(s.Headers),
		Command:             s.Command,
		Args:                s.Args,
		Env:                 mcp.MaskHeaders(s.Env),
		HealthCheckInterval: s.HealthCheckInterval,
		ProxyConfig:         mcp.MaskProxyConfig(s.ProxyConfig),
		HasCredentials:      mcp.ServerHasCredentials(s),
		OwnerId:             s.OwnerID,
		TenantId:            s.TenantID,
		ToolCount:           int32(s.ToolCount),
		Status:              toMCPStatus(s.Status),
		CreatedAt:           formatTime(s.CreatedAt),
		UpdatedAt:           formatTime(s.UpdatedAt),
	}
	if withTools {
		out.Tools = make([]*v1.MCPTool, 0, len(s.Tools))
		for i := range s.Tools {
			out.Tools = append(out.Tools, toMCPTool(&s.Tools[i]))
		}
	}
	if out.ToolCount == 0 && len(s.Tools) > 0 {
		out.ToolCount = int32(len(s.Tools))
	}
	return out
}

func toMCPTool(t *mcp.Tool) *v1.MCPTool {
	return &v1.MCPTool{
		Id:              t.ID,
		McpServerId:     t.ServerID,
		McpServerName:   t.ServerName,
		Namespace:       t.Namespace,
		ToolName:        t.ToolName,
		UniqueName:      t.UniqueName,
		DisplayName:     t.DisplayName,
		Description:     t.Description,
		InputSchema:     t.InputSchema,
		OutputSchema:    t.OutputSchema,
		Examples:        t.Examples,
		Tags:            t.Tags,
		Enabled:         t.Enabled,
		Vectorized:      t.Vectorized,
		Version:         t.Version,
		Route:           t.Route,
		Idempotent:      t.Idempotent,
		RequireApproval: t.RequireApproval,
		Approvers:       t.Approvers,
		CreatedAt:       formatTime(t.CreatedAt),
		UpdatedAt:       formatTime(t.UpdatedAt),
	}
}

func toMCPStatus(st mcp.Status) *v1.MCPStatus {
	return &v1.MCPStatus{
		McpServerId:     st.ServerID,
		ServerName:      st.ServerName,
		Running:         st.Running,
		LastPingAt:      formatTime(st.LastPingAt),
		LastSyncAt:      formatTime(st.LastSyncAt),
		ToolCount:       int32(st.ToolCount),
		ErrorMsg:        st.ErrorMsg,
		HttpClient:      st.HTTPClient,
		ProtocolVersion: st.ProtocolVersion,
		ServerVersion:   st.ServerVersion,
	}
}

func toSyncResult(r mcp.SyncResult) *v1.SyncResult {
	return &v1.SyncResult{
		McpServerId:   r.ServerID,
		McpServerName: r.ServerName,
		Fetched:       int32(r.Fetched),
		Added:         int32(r.Added),
		Updated:       int32(r.Updated),
		Removed:       int32(r.Removed),
		Vectorized:    int32(r.Vectorized),
		Warning:       r.Warning,
	}
}

func toCallReply(r *mcp.CallResult) *v1.CallMCPToolReply {
	out := &v1.CallMCPToolReply{
		IsError:    r.IsError,
		Structured: r.Structured,
		ElapsedMs:  r.ElapsedMs,
		Content:    make([]*v1.MCPContent, 0, len(r.Content)),
	}
	for _, c := range r.Content {
		out.Content = append(out.Content, &v1.MCPContent{Type: c.Type, Text: c.Text, Data: c.Data})
	}
	return out
}

// parseCallArgs 工具参数：空串视为无参，非法 JSON 直接 400
func parseCallArgs(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]any{}, nil
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil, badRequest(fmt.Sprintf("arguments 不是合法的 JSON 对象: %v", err))
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, nil
}

// toToolApproval 审批单 → 协议消息（字段名即原 JSON 契约，空值按 proto3 语义省略）。
func toToolApproval(a *mcp.ToolApproval) *v1.ToolApproval {
	out := &v1.ToolApproval{
		Id:          a.ID,
		ToolId:      a.ToolID,
		ToolName:    a.ToolName,
		McpServerId: a.ServerID,
		Risk:        string(a.Risk),
		UserId:      a.UserID,
		TenantId:    a.TenantID,
		ArgsDigest:  a.ArgsDigest,
		ArgsBrief:   a.ArgsBrief,
		Status:      string(a.Status),
		RequestedAt: formatTime(a.RequestedAt),
		ExpiresAt:   formatTime(a.ExpiresAt),
		DecidedBy:   a.DecidedBy,
		Comment:     a.Comment,
	}
	if !a.DecidedAt.IsZero() {
		out.DecidedAt = formatTime(a.DecidedAt)
	}
	return out
}
