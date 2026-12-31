package service

// 统一资源领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运，授权判定留在 internal/biz/resource。

import (
	resourcev1 "go_agent/api/resource/v1"
	"go_agent/internal/biz/resource"
)

func toResource(r *resource.Resource) *resourcev1.Resource {
	if r == nil {
		return nil
	}
	return &resourcev1.Resource{
		ResourceId:   r.ResourceID,
		TenantId:     r.TenantID,
		SpaceId:      r.SpaceID,
		OwnerId:      r.OwnerID,
		ResourceType: r.ResourceType,
		Name:         r.Name,
		Description:  r.Description,
		Visibility:   r.Visibility,
		Version:      r.Version,
		Status:       r.Status,
		CreatedAt:    formatTime(r.CreatedAt),
		UpdatedAt:    formatTime(r.UpdatedAt),
	}
}

func resourceFromProto(r *resourcev1.Resource) *resource.Resource {
	return &resource.Resource{
		ResourceID:   r.GetResourceId(),
		TenantID:     r.GetTenantId(),
		SpaceID:      r.GetSpaceId(),
		OwnerID:      r.GetOwnerId(),
		ResourceType: r.GetResourceType(),
		Name:         r.GetName(),
		Description:  r.GetDescription(),
		Visibility:   r.GetVisibility(),
		Version:      r.GetVersion(),
		Status:       r.GetStatus(),
	}
}

func toGrant(g *resource.Grant) *resourcev1.Grant {
	if g == nil {
		return nil
	}
	return &resourcev1.Grant{
		Id:            g.ID,
		ResourceId:    g.ResourceID,
		PrincipalType: g.PrincipalType,
		PrincipalId:   g.PrincipalID,
		Action:        g.Action,
		Effect:        g.Effect,
		CreatedAt:     formatTime(g.CreatedAt),
	}
}

func toResourceVersion(v *resource.Version) *resourcev1.Version {
	if v == nil {
		return nil
	}
	return &resourcev1.Version{
		ResourceId: v.ResourceID,
		Version:    v.Version,
		Snapshot:   v.Snapshot,
		Checksum:   v.Checksum,
		CreatedBy:  v.CreatedBy,
		CreatedAt:  formatTime(v.CreatedAt),
	}
}
