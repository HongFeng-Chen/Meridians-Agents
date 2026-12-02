package mcp

// MCP 服务/工具的资源级访问控制。
//
// 设计要点（与 agentfactory/authz.go 同构，避免 biz 层之间编译期耦合）：
//   - 授权锚点是「MCP 服务」，resource_id 约定 mcp:<服务名>。工具继承所属
//     服务的授权——一个服务下的工具是随 tools/list 动态增删的，逐个登记
//     会在同步时反复失效，服务级授权才是稳定锚点。
//   - Access 由外部（data 层适配器）绑定 resource.UseCase 后注入；nil 表示
//     未启用访问控制（兼容平台内置服务与旧数据）。
//   - 「未登记 → 放行」是刻意的兼容策略：平台内置 server（platform）与历史
//     服务没有归属记录，不能因为接入授权就被一刀切拒绝。只有显式登记过
//     归属的服务才进入判定。
//
// 调用方：
//   - CreateServer   → Register 登记归属（当前用户 + 当前租户）
//   - ListTools      → accessibleServerIDs 收敛可见工具（聊天/创建 Agent 目录）
//   - SearchTools    → 同上（语义召回）
//   - CallTool       → CanUse 执行前判权（聊天/任务/管理面三条路径共用）
//   - DeleteServer   → Unregister 注销资源（共享授权随服务一起清理）

import (
	"context"

	"go_agent/internal/pkg/principal"
)

// ServerAccess MCP 服务资源访问控制端口。
type ServerAccess interface {
	// Register 登记服务归属：owner=当前用户，tenant=当前租户。
	// 平台内置服务（无 principal / 系统上下文）应跳过登记，返回 (false, nil)。
	Register(ctx context.Context, p *principal.Principal, serverName string) (bool, error)

	// Unregister 注销服务资源（连同共享授权）。
	Unregister(ctx context.Context, serverName string) error

	// CanUse 判断当前身份能否使用某服务（read + execute 都要过）。
	// 未登记的服务返回 true（兼容放行）。
	CanUse(ctx context.Context, p *principal.Principal, serverName string) (bool, error)
}

// SetServerAccess 注入访问控制端口（wire 装配时调用；nil = 关闭访问控制）。
func (u *UseCase) SetServerAccess(a ServerAccess) { u.access = a }

// MCPServerResourceID 服务资源 ID 约定（共享 API 与运行时判权共用）。
func MCPServerResourceID(serverName string) string { return "mcp:" + serverName }

// accessibleServerIDs 返回当前身份可访问的 MCP 服务 ID 集合。
// access=nil 时返回 nil（表示不过滤）。逐个服务调用 CanUse（未登记放行），
// MCP 服务数量有界（个位数到几十），逐个判定比拼 SQL 更不容易出错。
func (u *UseCase) accessibleServerIDs(ctx context.Context) (map[uint64]bool, error) {
	if u.access == nil {
		return nil, nil
	}
	servers, err := u.repo.ListServers(ctx, ServerFilter{Limit: 10000})
	if err != nil {
		return nil, err
	}
	p := principal.From(ctx)
	// 平台管理员拥有全量视角：不做收敛（否则管理面会漏掉他人登记的服务）。
	if p != nil && p.Admin {
		return nil, nil
	}
	allowed := make(map[uint64]bool, len(servers))
	for i := range servers {
		ok, err := u.access.CanUse(ctx, p, servers[i].Name)
		if err != nil {
			// 判权存储故障：保守拒绝该服务（与 agentfactory 运行时同策略）
			continue
		}
		if ok {
			allowed[servers[i].ID] = true
		}
	}
	return allowed, nil
}

// filterToolsByAccess 按可访问服务集合过滤工具；allowed=nil 表示不过滤。
func filterToolsByAccess(tools []Tool, allowed map[uint64]bool) []Tool {
	if allowed == nil {
		return tools
	}
	out := make([]Tool, 0, len(tools))
	for i := range tools {
		if allowed[tools[i].ServerID] {
			out = append(out, tools[i])
		}
	}
	return out
}
