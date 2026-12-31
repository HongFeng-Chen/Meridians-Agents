package service

// 知识空间领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运，权限与树约束留在 internal/biz/space。

import (
	spacev1 "go_agent/api/space/v1"
	"go_agent/internal/biz/space"
)

func toSpace(s *space.Space) *spacev1.Space {
	if s == nil {
		return nil
	}
	return &spacev1.Space{
		SpaceId:         s.SpaceID,
		ParentSpaceId:   s.ParentSpaceID,
		TenantId:        s.TenantID,
		OwnerId:         s.OwnerID,
		Name:            s.Name,
		Description:     s.Description,
		SpaceType:       s.SpaceType,
		InheritanceMode: s.InheritanceMode,
		Path:            s.Path,
		Depth:           int32(s.Depth),
		Status:          s.Status,
		CreatedAt:       formatTime(s.CreatedAt),
		UpdatedAt:       formatTime(s.UpdatedAt),
	}
}

func toSpaces(list []space.Space) []*spacev1.Space {
	out := make([]*spacev1.Space, 0, len(list))
	for i := range list {
		out = append(out, toSpace(&list[i]))
	}
	return out
}

func toSpaceShare(sh *space.Share) *spacev1.Share {
	if sh == nil {
		return nil
	}
	return &spacev1.Share{
		Id:            sh.ID,
		SpaceId:       sh.SpaceID,
		PrincipalType: sh.PrincipalType,
		PrincipalId:   sh.PrincipalID,
		Actions:       sh.Actions,
		CreatedAt:     formatTime(sh.CreatedAt),
	}
}
