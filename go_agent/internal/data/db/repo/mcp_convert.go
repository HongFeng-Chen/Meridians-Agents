package repo

import (
	"encoding/json"
	"go_agent/internal/biz/mcp"
	"go_agent/internal/data/db/models"
	"strings"
)

func serverToBiz(po *models.MCPServerPO) *mcp.Server {
	return &mcp.Server{
		ID:                  po.ID,
		Name:                po.Name,
		Namespace:           po.Namespace,
		Transport:           po.Transport,
		Enabled:             po.Enabled,
		Description:         po.Description,
		Endpoint:            po.Endpoint,
		Headers:             decodeMap(po.Headers),
		Command:             po.Command,
		Args:                decodeList(po.Args),
		Env:                 decodeMap(po.Env),
		ProxyConfig:         po.ProxyConfig,
		HealthCheckInterval: po.HealthCheckInterval,
		OwnerID:             po.OwnerID,
		TenantID:            po.TenantID,
		CreatedAt:           po.CreatedAt,
		UpdatedAt:           po.UpdatedAt,
	}
}

func serverFromBiz(s *mcp.Server) *models.MCPServerPO {
	return &models.MCPServerPO{
		ID:                  s.ID,
		Name:                s.Name,
		Namespace:           s.EffectiveNamespace(),
		Transport:           s.Transport,
		Enabled:             s.Enabled,
		Description:         s.Description,
		Endpoint:            s.Endpoint,
		Headers:             encodeMap(s.Headers),
		Command:             s.Command,
		Args:                encodeList(s.Args),
		Env:                 encodeMap(s.Env),
		ProxyConfig:         s.ProxyConfig,
		HealthCheckInterval: s.HealthCheckInterval,
		OwnerID:             s.OwnerID,
		TenantID:            s.TenantID,
	}
}

func toolToBiz(po *models.ToolPO, serverName, namespace string) *mcp.Tool {
	return &mcp.Tool{
		ID:              po.ID,
		ServerID:        po.MCPServerID,
		ServerName:      serverName,
		Namespace:       namespace,
		ToolName:        po.ToolName,
		UniqueName:      po.UniqueName,
		DisplayName:     po.DisplayName,
		Description:     po.Description,
		InputSchema:     po.InputSchema,
		OutputSchema:    po.OutputSchema,
		Examples:        decodeList(po.Examples),
		Tags:            decodeList(po.Tags),
		Enabled:         po.Enabled,
		Vectorized:      po.Vectorized,
		Version:         po.Version,
		Route:           po.Route,
		Idempotent:      po.Idempotent,
		RequireApproval: po.RequireApproval,
		Approvers:       decodeList(po.Approvers),
		CreatedAt:       po.CreatedAt,
		UpdatedAt:       po.UpdatedAt,
	}
}

// encodeList / encodeMap 输出合法 JSON：headers / args / env 是 MySQL 的 JSON 列，
// 空串会被服务端直接拒绝（Error 3140），所以空集合也要写成 [] / {}。
func encodeList(list []string) string {
	if len(list) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func encodeMap(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func decodeMap(s string) map[string]string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil
	}
	return out
}

func toolFromBiz(serverID uint64, t *mcp.Tool) *models.ToolPO {
	return &models.ToolPO{
		MCPServerID:     serverID,
		ToolName:        clip(strings.TrimSpace(t.ToolName), 128),
		UniqueName:      clip(strings.TrimSpace(t.UniqueName), 256),
		DisplayName:     clip(strings.TrimSpace(t.DisplayName), 191),
		Description:     t.Description,
		InputSchema:     t.InputSchema,
		OutputSchema:    t.OutputSchema,
		Examples:        encodeList(t.Examples),
		Tags:            encodeList(t.Tags),
		Enabled:         t.Enabled,
		Vectorized:      t.Vectorized,
		Version:         clip(strings.TrimSpace(t.Version), 64),
		Route:           t.Route,
		Idempotent:      t.Idempotent,
		RequireApproval: t.RequireApproval,
		Approvers:       encodeList(t.Approvers),
	}
}
