package data

// MCP 服务资源访问控制适配器：把 resource.UseCase 绑定到 biz/mcp.ServerAccess 端口。
//
// 放在 data 层是为了不让 biz/mcp 直接依赖 biz/resource（与 agentfactory 的
// ResourceAuthorizer 同构，保持 biz 层之间低耦合）。

import (
	"context"
	"fmt"
	"strings"

	"go_agent/internal/biz/mcp"
	"go_agent/internal/biz/resource"
	"go_agent/internal/pkg/principal"
)

// mcpServerAccess 实现 mcp.ServerAccess。
type mcpServerAccess struct {
	res *resource.UseCase
}

var _ mcp.ServerAccess = (*mcpServerAccess)(nil)

// NewMCPServerAccess 构造访问控制适配器。
func NewMCPServerAccess(res *resource.UseCase) mcp.ServerAccess {
	return &mcpServerAccess{res: res}
}

// Register 登记服务归属。平台内置服务跳过（保持兼容放行，任何用户可用）。
// 返回 bool 表示是否实际登记。
func (a *mcpServerAccess) Register(ctx context.Context, p *principal.Principal, serverName string) (bool, error) {
	if a.res == nil || p == nil {
		return false, nil
	}
	if mcp.IsInternalServer(serverName) {
		return false, nil // 平台内置服务：公共能力，不纳入共享体系
	}
	// 缺省身份（无认证的内部调用，如部分 AI 平台导入）：不登记，保持兼容放行。
	// 否则 owner=default 会让除 default 外的所有人都用不了这个服务。
	if strings.TrimSpace(p.SubjectID) == "" || strings.TrimSpace(p.SubjectID) == "default" {
		return false, nil
	}
	rid := mcp.MCPServerResourceID(serverName)
	// 历史同名资源（如手工登记过）不重复登记；重复登记会返回 ErrConflict。
	if registered, err := a.res.Registered(ctx, rid); err != nil {
		return false, err
	} else if registered {
		return false, nil
	}
	_, err := a.res.Register(ctx, p, &resource.Resource{
		ResourceID:   rid,
		ResourceType: resource.TypeMCPServer,
		Name:         serverName,
		Visibility:   resource.VisibilityPrivate, // 默认仅归属人可见，共享靠显式 Grant
	})
	if err != nil {
		return false, fmt.Errorf("登记 MCP 服务资源失败: %w", err)
	}
	return true, nil
}

// Unregister 注销服务资源（连同共享授权，由 resource 仓储级联删除 grant）。
func (a *mcpServerAccess) Unregister(ctx context.Context, serverName string) error {
	if a.res == nil || mcp.IsInternalServer(serverName) {
		return nil
	}
	rid := mcp.MCPServerResourceID(serverName)
	registered, err := a.res.Registered(ctx, rid)
	if err != nil || !registered {
		return err // 未登记（历史服务）无需注销
	}
	p := principal.From(ctx)
	if err := a.res.Delete(ctx, p, rid); err != nil {
		return err
	}
	return nil
}

// CanUse 判断当前身份能否使用某服务。
// 未登记服务（平台内置 / 历史服务）兼容放行；已登记服务要求 read + execute 都通过。
func (a *mcpServerAccess) CanUse(ctx context.Context, p *principal.Principal, serverName string) (bool, error) {
	if a.res == nil || p == nil {
		return true, nil // 未启用访问控制：全放行
	}
	rid := mcp.MCPServerResourceID(serverName)
	registered, err := a.res.Registered(ctx, rid)
	if err != nil {
		return false, err
	}
	if !registered {
		return true, nil // 未登记：兼容放行
	}
	for _, action := range []string{resource.ActionRead, resource.ActionExecute} {
		ok, err := a.res.Check(ctx, p, rid, action)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}
