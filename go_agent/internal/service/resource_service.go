package service

// 统一资源域（V2）：资源元数据、显式授权与 Agent / MCP / 技能共享。
//
// 本文件是 api/resource/v1/resource.proto 的服务端实现：只做协议 ↔ 领域模型转换，
// 归属、可见性、授权判定与默认拒绝规则全部在 internal/biz/resource。
//
// 三类共享是资源授权的薄封装：资源 ID 约定 agent:<key> / mcp:<name> / skill:<name>，
// 共享固定授予 read + execute。

import (
	"context"
	"strings"

	resourcev1 "go_agent/api/resource/v1"
	"go_agent/internal/biz/resource"
	"go_agent/internal/pkg/principal"
)

// ResourceService 统一资源、授权与共享。
type ResourceService struct {
	resourcev1.UnimplementedResourceServiceServer

	uc *resource.UseCase
}

var (
	_ resourcev1.ResourceServiceHTTPServer = (*ResourceService)(nil)
	_ resourcev1.ResourceServiceServer     = (*ResourceService)(nil)
)

// NewResourceService 创建统一资源服务
func NewResourceService(uc *resource.UseCase) *ResourceService {
	return &ResourceService{uc: uc}
}

// ListResources 可见资源列表。
func (s *ResourceService) ListResources(ctx context.Context, req *resourcev1.ListResourcesRequest) (*resourcev1.ResourceListReply, error) {
	list, err := s.uc.List(ctx, principal.From(ctx), resource.Filter{
		SpaceID:      strings.TrimSpace(req.GetSpaceId()),
		ResourceType: strings.TrimSpace(req.GetType()),
		OwnerID:      strings.TrimSpace(req.GetOwner()),
	})
	if err != nil {
		return nil, mapResourceErr(err)
	}
	out := &resourcev1.ResourceListReply{Resources: make([]*resourcev1.Resource, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		out.Resources = append(out.Resources, toResource(&list[i]))
	}
	return out, nil
}

// CreateResource 登记资源元数据。
func (s *ResourceService) CreateResource(ctx context.Context, req *resourcev1.Resource) (*resourcev1.Resource, error) {
	got, err := s.uc.Register(ctx, principal.From(ctx), resourceFromProto(req))
	if err != nil {
		return nil, mapResourceErr(err)
	}
	return toResource(got), nil
}

// GetResource 资源详情。
func (s *ResourceService) GetResource(ctx context.Context, req *resourcev1.GetResourceRequest) (*resourcev1.Resource, error) {
	got, err := s.uc.Get(ctx, principal.From(ctx), req.GetResourceId())
	if err != nil {
		return nil, mapResourceErr(err)
	}
	return toResource(got), nil
}

// UpdateResource 更新元数据并追加版本快照。
func (s *ResourceService) UpdateResource(ctx context.Context, req *resourcev1.UpdateResourceRequest) (*resourcev1.Resource, error) {
	in := resourceFromProto(req.GetResource())
	// 查询参数是规范入口；兼容请求体里带 resource_id（原手写实现同口径）
	rid := strings.TrimSpace(req.GetResourceId())
	if rid == "" {
		rid = strings.TrimSpace(req.GetResource().GetResourceId())
	}
	in.ResourceID = rid
	got, err := s.uc.Update(ctx, principal.From(ctx), in)
	if err != nil {
		return nil, mapResourceErr(err)
	}
	return toResource(got), nil
}

// DeleteResource 删除资源。
func (s *ResourceService) DeleteResource(ctx context.Context, req *resourcev1.DeleteResourceRequest) (*resourcev1.DeletedReply, error) {
	if err := s.uc.Delete(ctx, principal.From(ctx), req.GetResourceId()); err != nil {
		return nil, mapResourceErr(err)
	}
	return &resourcev1.DeletedReply{Deleted: true}, nil
}

// CheckResource 资源授权判定。
func (s *ResourceService) CheckResource(ctx context.Context, req *resourcev1.CheckResourceRequest) (*resourcev1.CheckResourceReply, error) {
	ok, err := s.uc.Check(ctx, principal.From(ctx), req.GetResourceId(), req.GetAction())
	if err != nil {
		return nil, mapResourceErr(err)
	}
	return &resourcev1.CheckResourceReply{Allowed: ok, Action: req.GetAction()}, nil
}

// ListResourceGrants 显式授权清单。
func (s *ResourceService) ListResourceGrants(ctx context.Context, req *resourcev1.ListResourceGrantsRequest) (*resourcev1.ResourceGrantsReply, error) {
	list, err := s.uc.Grants(ctx, principal.From(ctx), req.GetResourceId())
	if err != nil {
		return nil, mapResourceErr(err)
	}
	out := &resourcev1.ResourceGrantsReply{Grants: make([]*resourcev1.Grant, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		out.Grants = append(out.Grants, toGrant(&list[i]))
	}
	return out, nil
}

// GrantResource 显式授权。
func (s *ResourceService) GrantResource(ctx context.Context, req *resourcev1.GrantResourceRequest) (*resourcev1.OkReply, error) {
	g := req.GetGrant()
	if err := s.uc.Grant(ctx, principal.From(ctx), req.GetResourceId(),
		g.GetPrincipalType(), g.GetPrincipalId(), g.GetActions(), g.GetEffect()); err != nil {
		return nil, mapResourceErr(err)
	}
	return &resourcev1.OkReply{Ok: true}, nil
}

// RevokeResource 撤销显式授权。
func (s *ResourceService) RevokeResource(ctx context.Context, req *resourcev1.RevokeResourceRequest) (*resourcev1.DeletedReply, error) {
	if err := s.uc.Revoke(ctx, principal.From(ctx), req.GetResourceId(),
		req.GetPrincipalType(), req.GetPrincipalId(), req.GetAction()); err != nil {
		return nil, mapResourceErr(err)
	}
	return &resourcev1.DeletedReply{Deleted: true}, nil
}

// ListResourceVersions 版本历史。
func (s *ResourceService) ListResourceVersions(ctx context.Context, req *resourcev1.ListResourceVersionsRequest) (*resourcev1.ResourceVersionsReply, error) {
	list, err := s.uc.Versions(ctx, principal.From(ctx), req.GetResourceId())
	if err != nil {
		return nil, mapResourceErr(err)
	}
	out := &resourcev1.ResourceVersionsReply{Versions: make([]*resourcev1.Version, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		out.Versions = append(out.Versions, toResourceVersion(&list[i]))
	}
	return out, nil
}

// ListAgentShares Agent 可使用人员列表。
func (s *ResourceService) ListAgentShares(ctx context.Context, req *resourcev1.ListAgentSharesRequest) (*resourcev1.ShareUsersReply, error) {
	key := strings.TrimSpace(req.GetAgentKey())
	if key == "" {
		return nil, badRequest("agent_key 必填")
	}
	return s.listShares(ctx, "agent:"+key)
}

// GrantAgentShare 共享 Agent 给同租户用户（read + execute）。
func (s *ResourceService) GrantAgentShare(ctx context.Context, req *resourcev1.GrantAgentShareRequest) (*resourcev1.OkReply, error) {
	key, user := strings.TrimSpace(req.GetAgentKey()), strings.TrimSpace(req.GetUsername())
	if key == "" || user == "" {
		return nil, badRequest("agent_key 与 username 必填")
	}
	return s.grantShare(ctx, "agent:"+key, user)
}

// RevokeAgentShare 撤销 Agent 共享。
func (s *ResourceService) RevokeAgentShare(ctx context.Context, req *resourcev1.RevokeAgentShareRequest) (*resourcev1.DeletedReply, error) {
	key, user := strings.TrimSpace(req.GetAgentKey()), strings.TrimSpace(req.GetUsername())
	if key == "" || user == "" {
		return nil, badRequest("agent_key 与 username 必填")
	}
	return s.revokeShare(ctx, "agent:"+key, user)
}

// ListMCPShares MCP 服务可使用人员列表。
func (s *ResourceService) ListMCPShares(ctx context.Context, req *resourcev1.ListMCPSharesRequest) (*resourcev1.ShareUsersReply, error) {
	name := strings.TrimSpace(req.GetServerName())
	if name == "" {
		return nil, badRequest("server_name 必填")
	}
	return s.listShares(ctx, "mcp:"+name)
}

// GrantMCPShare 共享 MCP 服务给同租户用户（read + execute）。
func (s *ResourceService) GrantMCPShare(ctx context.Context, req *resourcev1.GrantMCPShareRequest) (*resourcev1.OkReply, error) {
	name, user := strings.TrimSpace(req.GetServerName()), strings.TrimSpace(req.GetUsername())
	if name == "" || user == "" {
		return nil, badRequest("server_name 与 username 必填")
	}
	return s.grantShare(ctx, "mcp:"+name, user)
}

// RevokeMCPShare 撤销 MCP 服务共享。
func (s *ResourceService) RevokeMCPShare(ctx context.Context, req *resourcev1.RevokeMCPShareRequest) (*resourcev1.DeletedReply, error) {
	name, user := strings.TrimSpace(req.GetServerName()), strings.TrimSpace(req.GetUsername())
	if name == "" || user == "" {
		return nil, badRequest("server_name 与 username 必填")
	}
	return s.revokeShare(ctx, "mcp:"+name, user)
}

// ListSkillShares 技能可使用人员列表。
func (s *ResourceService) ListSkillShares(ctx context.Context, req *resourcev1.ListSkillSharesRequest) (*resourcev1.ShareUsersReply, error) {
	name := strings.TrimSpace(req.GetSkillName())
	if name == "" {
		return nil, badRequest("skill_name 必填")
	}
	return s.listShares(ctx, "skill:"+name)
}

// GrantSkillShare 共享技能给同租户用户（read + execute）。
func (s *ResourceService) GrantSkillShare(ctx context.Context, req *resourcev1.GrantSkillShareRequest) (*resourcev1.OkReply, error) {
	name, user := strings.TrimSpace(req.GetSkillName()), strings.TrimSpace(req.GetUsername())
	if name == "" || user == "" {
		return nil, badRequest("skill_name 与 username 必填")
	}
	return s.grantShare(ctx, "skill:"+name, user)
}

// RevokeSkillShare 撤销技能共享。
func (s *ResourceService) RevokeSkillShare(ctx context.Context, req *resourcev1.RevokeSkillShareRequest) (*resourcev1.DeletedReply, error) {
	name, user := strings.TrimSpace(req.GetSkillName()), strings.TrimSpace(req.GetUsername())
	if name == "" || user == "" {
		return nil, badRequest("skill_name 与 username 必填")
	}
	return s.revokeShare(ctx, "skill:"+name, user)
}

// listShares 列出某资源上授予用户的显式授权（只取 user 主体）。
func (s *ResourceService) listShares(ctx context.Context, resourceID string) (*resourcev1.ShareUsersReply, error) {
	list, err := s.uc.Grants(ctx, principal.From(ctx), resourceID)
	if err != nil {
		return nil, mapResourceErr(err)
	}
	out := &resourcev1.ShareUsersReply{Shares: make([]*resourcev1.ShareUser, 0, len(list))}
	for _, g := range list {
		if g.PrincipalType != resource.PrincipalUser {
			continue
		}
		out.Shares = append(out.Shares, &resourcev1.ShareUser{
			Username: g.PrincipalID,
			Action:   g.Action,
			Effect:   g.Effect,
		})
	}
	out.Total = int32(len(out.Shares))
	return out, nil
}

// grantShare 共享 = 授予 user 主体 read + execute。
func (s *ResourceService) grantShare(ctx context.Context, resourceID, username string) (*resourcev1.OkReply, error) {
	if err := s.uc.Grant(ctx, principal.From(ctx), resourceID,
		resource.PrincipalUser, username,
		[]string{resource.ActionRead, resource.ActionExecute}, resource.EffectAllow); err != nil {
		return nil, mapResourceErr(err)
	}
	return &resourcev1.OkReply{Ok: true}, nil
}

// revokeShare 撤销共享 = 逐个动作撤销 read + execute。
func (s *ResourceService) revokeShare(ctx context.Context, resourceID, username string) (*resourcev1.DeletedReply, error) {
	p := principal.From(ctx)
	for _, action := range []string{resource.ActionRead, resource.ActionExecute} {
		if err := s.uc.Revoke(ctx, p, resourceID, resource.PrincipalUser, username, action); err != nil {
			return nil, mapResourceErr(err)
		}
	}
	return &resourcev1.DeletedReply{Deleted: true}, nil
}
