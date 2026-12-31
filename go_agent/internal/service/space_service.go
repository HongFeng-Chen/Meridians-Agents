package service

// 知识空间域（V2）：空间树、空间共享、文档整理与入库进度入口。
//
// 本文件是 api/space/v1/space.proto 的服务端实现：只做协议 ↔ 领域模型转换与参数校验，
// 空间权限与树约束全部在 internal/biz/space；文档移动 / 索引补齐复用 internal/biz/rag。
//
// 路由保留 /api/v2 前缀（与前端既有契约一致）；鉴权与限流由 server 中间件统一完成，
// 身份只从 principal.From(ctx) 取，不信任请求体里自报的 tenant / owner。

import (
	"context"
	"strconv"
	"strings"

	ragv1 "go_agent/api/rag/v1"
	spacev1 "go_agent/api/space/v1"
	"go_agent/internal/biz/rag"
	"go_agent/internal/biz/space"
	"go_agent/internal/pkg/principal"
)

// SpaceService 知识空间、空间共享与文档整理。
type SpaceService struct {
	spacev1.UnimplementedSpaceServiceServer

	spaceUC *space.UseCase
	ragUC   *rag.Rag
}

var (
	_ spacev1.SpaceServiceHTTPServer = (*SpaceService)(nil)
	_ spacev1.SpaceServiceServer     = (*SpaceService)(nil)
)

// NewSpaceService 创建知识空间服务
func NewSpaceService(spaceUC *space.UseCase, ragUC *rag.Rag) *SpaceService {
	return &SpaceService{spaceUC: spaceUC, ragUC: ragUC}
}

// ListSpaces 全部可见空间。
func (s *SpaceService) ListSpaces(ctx context.Context, _ *spacev1.ListSpacesRequest) (*spacev1.SpaceListReply, error) {
	list, err := s.spaceUC.List(ctx, principal.From(ctx))
	if err != nil {
		return nil, mapSpaceErr(err)
	}
	return &spacev1.SpaceListReply{Spaces: toSpaces(list), Total: int32(len(list))}, nil
}

// CreateSpace 创建空间。
func (s *SpaceService) CreateSpace(ctx context.Context, req *spacev1.SpaceCreateRequest) (*spacev1.Space, error) {
	out, err := s.spaceUC.Create(ctx, principal.From(ctx), space.CreateInput{
		SpaceID:         req.GetSpaceId(),
		ParentSpaceID:   req.GetParentSpaceId(),
		Name:            req.GetName(),
		Description:     req.GetDescription(),
		SpaceType:       req.GetSpaceType(),
		InheritanceMode: req.GetInheritanceMode(),
		TenantID:        req.GetTenantId(),
		OwnerID:         req.GetOwnerId(),
	})
	if err != nil {
		return nil, mapSpaceErr(err)
	}
	return toSpace(out), nil
}

// GetSpace 空间详情。
func (s *SpaceService) GetSpace(ctx context.Context, req *spacev1.GetSpaceRequest) (*spacev1.Space, error) {
	out, err := s.spaceUC.Get(ctx, principal.From(ctx), req.GetSpaceId())
	if err != nil {
		return nil, mapSpaceErr(err)
	}
	return toSpace(out), nil
}

// UpdateSpace 更新空间元数据或移动子树。
func (s *SpaceService) UpdateSpace(ctx context.Context, req *spacev1.UpdateSpaceRequest) (*spacev1.Space, error) {
	patch := req.GetPatch()
	if patch == nil {
		return nil, badRequest("请求体不能为空")
	}
	out, err := s.spaceUC.Update(ctx, principal.From(ctx), req.GetSpaceId(), space.UpdateInput{
		Name:            patch.GetName(),
		Description:     patch.GetDescription(),
		InheritanceMode: patch.GetInheritanceMode(),
		ParentSpaceID:   patch.ParentSpaceId,
	})
	if err != nil {
		return nil, mapSpaceErr(err)
	}
	return toSpace(out), nil
}

// DeleteSpace 删除空间。
func (s *SpaceService) DeleteSpace(ctx context.Context, req *spacev1.DeleteSpaceRequest) (*spacev1.DeletedReply, error) {
	if err := s.spaceUC.Delete(ctx, principal.From(ctx), req.GetSpaceId()); err != nil {
		return nil, mapSpaceErr(err)
	}
	return &spacev1.DeletedReply{Deleted: true}, nil
}

// ListSpaceChildren 子空间列表。
func (s *SpaceService) ListSpaceChildren(ctx context.Context, req *spacev1.GetSpaceRequest) (*spacev1.SpaceListReply, error) {
	list, err := s.spaceUC.Children(ctx, principal.From(ctx), req.GetSpaceId())
	if err != nil {
		return nil, mapSpaceErr(err)
	}
	return &spacev1.SpaceListReply{Spaces: toSpaces(list), Total: int32(len(list))}, nil
}

// ReorderSpaces 兄弟空间重排。
func (s *SpaceService) ReorderSpaces(ctx context.Context, req *spacev1.ReorderSpacesRequest) (*spacev1.ReorderSpacesReply, error) {
	if err := s.spaceUC.Reorder(ctx, principal.From(ctx), req.GetOrderedIds()); err != nil {
		return nil, mapSpaceErr(err)
	}
	return &spacev1.ReorderSpacesReply{Reordered: int32(len(req.GetOrderedIds()))}, nil
}

// ListSpaceShares 空间显式授权清单。
func (s *SpaceService) ListSpaceShares(ctx context.Context, req *spacev1.ListSpaceSharesRequest) (*spacev1.SpaceSharesReply, error) {
	list, err := s.spaceUC.Shares(ctx, principal.From(ctx), req.GetSpaceId())
	if err != nil {
		return nil, mapSpaceErr(err)
	}
	out := &spacev1.SpaceSharesReply{Shares: make([]*spacev1.Share, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		out.Shares = append(out.Shares, toSpaceShare(&list[i]))
	}
	return out, nil
}

// GrantSpaceShare 授予空间权限。
func (s *SpaceService) GrantSpaceShare(ctx context.Context, req *spacev1.GrantSpaceShareRequest) (*spacev1.OkReply, error) {
	grant := req.GetShare()
	if _, err := s.spaceUC.Grant(ctx, principal.From(ctx), req.GetSpaceId(),
		grant.GetPrincipalType(), grant.GetPrincipalId(), grant.GetActions()); err != nil {
		return nil, mapSpaceErr(err)
	}
	return &spacev1.OkReply{Ok: true}, nil
}

// RevokeSpaceShare 撤销空间授权。
func (s *SpaceService) RevokeSpaceShare(ctx context.Context, req *spacev1.RevokeSpaceShareRequest) (*spacev1.DeletedReply, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(req.GetShareId()), 10, 64)
	if err != nil {
		return nil, badRequest("share_id 必须是数字")
	}
	if err := s.spaceUC.Revoke(ctx, principal.From(ctx), id); err != nil {
		return nil, mapSpaceErr(err)
	}
	return &spacev1.DeletedReply{Deleted: true}, nil
}

// MoveDoc 把文档移动到目标空间（权限双闸在 biz.MoveDoc）。
func (s *SpaceService) MoveDoc(ctx context.Context, req *spacev1.MoveDocRequest) (*ragv1.Document, error) {
	doc, err := s.ragUC.MoveDoc(ctx, req.GetDocId(), req.GetSpaceId())
	if err != nil {
		return nil, ragErr(err)
	}
	return toDocument(doc), nil
}

// SyncDocIndex 补建文档缺失的索引（仅向量 → 补图谱；仅图谱 → 补向量）。
func (s *SpaceService) SyncDocIndex(ctx context.Context, req *spacev1.SyncDocIndexRequest) (*ragv1.IngestResult, error) {
	res, err := s.ragUC.SyncDocIndex(ctx, req.GetDocId())
	if err != nil {
		return nil, ragErr(err)
	}
	return toIngestResult(res), nil
}
