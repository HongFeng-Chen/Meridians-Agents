package resource

import (
	"context"
	"errors"
	"fmt"
	"go_agent/internal/pkg/principal"
	"strings"
	"time"
)

// Grant 一条显式授权（一个主体 + 一个动作 + allow/deny）。
//
// 拆成「每个动作一行」而不是 actions JSON 数组：判权时能直接命中索引，
// 撤销单个动作也不需要读改写整行。
type Grant struct {
	ID            uint64    `json:"id"`
	ResourceID    string    `json:"resource_id"`
	PrincipalType string    `json:"principal_type"`
	PrincipalID   string    `json:"principal_id"`
	Action        string    `json:"action"`
	Effect        string    `json:"effect"`
	CreatedAt     time.Time `json:"created_at"`
}

// Revoke 撤销显式授权。
func (u *UseCase) Revoke(ctx context.Context, p *principal.Principal, resourceID, principalType, principalID, action string) error {
	r, err := u.repo.Get(ctx, strings.TrimSpace(resourceID))
	if err != nil {
		return err
	}
	ok, err := u.canManage(ctx, p, r)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: 需要 manage_permission 权限", ErrForbidden)
	}
	return u.repo.DeleteGrant(ctx, r.ResourceID,
		strings.ToLower(strings.TrimSpace(principalType)),
		strings.TrimSpace(principalID),
		strings.ToLower(strings.TrimSpace(action)))
}

// Grants 列出资源上的显式授权（需要 manage_permission）。
func (u *UseCase) Grants(ctx context.Context, p *principal.Principal, resourceID string) ([]Grant, error) {
	r, err := u.repo.Get(ctx, strings.TrimSpace(resourceID))
	if err != nil {
		return nil, err
	}
	ok, err := u.canManage(ctx, p, r)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: 需要 manage_permission 权限", ErrForbidden)
	}
	return u.repo.Grants(ctx, r.ResourceID)
}

// Versions 版本历史（read 即可看，但只返回当前租户资源）。
func (u *UseCase) Versions(ctx context.Context, p *principal.Principal, resourceID string) ([]Version, error) {
	if _, err := u.Get(ctx, p, resourceID); err != nil {
		return nil, err
	}
	return u.repo.ListVersions(ctx, strings.TrimSpace(resourceID))
}

// Check 资源授权判定（默认拒绝）。实现 V2 文档 4.4 的 ResourceAuthorization。
// Registered 资源是否已登记。
//
// 运行时二次授权必须区分「未登记」与「明确拒绝」：Check 对未登记资源
// 同样返回 false（默认拒绝），如果直接用 Check 的结论，所有还没接入
// resource.Register 的旧资源都会在运行时被一刀切拒绝。
func (u *UseCase) Registered(ctx context.Context, resourceID string) (bool, error) {
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return false, nil
	}
	_, err := u.repo.Get(ctx, resourceID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (u *UseCase) Check(ctx context.Context, p *principal.Principal, resourceID, action string) (bool, error) {
	if p == nil {
		return false, nil
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if !validActions[action] {
		return false, fmt.Errorf("%w: 未知动作 %q", ErrInvalid, action)
	}
	r, err := u.repo.Get(ctx, strings.TrimSpace(resourceID))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}

	// 2. 租户硬隔离：平台公共资源允许跨租户只读
	publicRead := r.Visibility == VisibilityPublic && action == ActionRead
	if r.TenantID != "" && r.TenantID != p.TenantID {
		if !publicRead && !p.Admin {
			return false, nil
		}
	}

	grants, err := u.repo.Grants(ctx, r.ResourceID)
	if err != nil {
		return false, err
	}
	// 3/4. 显式 Deny 优先，其次显式 Allow
	allowedByGrant, denied := matchGrants(grants, p, action)
	if denied {
		return false, nil
	}
	if allowedByGrant {
		return true, nil
	}

	// 5. 归属人：对自己登记的资源拥有全部动作
	if r.OwnerID != "" && r.OwnerID == p.SubjectID {
		return true, nil
	}

	// 5'. 空间继承：资源挂在某个空间下，且该空间对调用方可见
	if r.SpaceID != "" && u.spaces != nil {
		ids, err := u.spaces.AllowedSpaceIDs(ctx, p)
		if err != nil {
			return false, err
		}
		if contains(ids, r.SpaceID) {
			return true, nil
		}
	}

	// 6. 平台公共资源只读
	if publicRead {
		return true, nil
	}
	// 租户共享资源：同租户可读（写操作仍要求显式授权或归属）
	if r.Visibility == VisibilityTenant && r.TenantID == p.TenantID && action == ActionRead {
		return true, nil
	}
	return false, nil
}

func (u *UseCase) canManage(ctx context.Context, p *principal.Principal, r *Resource) (bool, error) {
	if p == nil || r == nil {
		return false, nil
	}
	if p.Admin {
		return true, nil
	}
	if r.OwnerID != "" && r.OwnerID == p.SubjectID {
		return true, nil
	}
	grants, err := u.repo.Grants(ctx, r.ResourceID)
	if err != nil {
		return false, err
	}
	allowed, denied := matchGrants(grants, p, ActionManagePermission)
	return allowed && !denied, nil
}

// matchGrants 判断显式授权是否命中当前主体。
//
// 命中规则：
//   - user / service：principal_id == subjectID
//   - department：principal_id ∈ 调用方部门
//   - tenant：principal_id == 租户
//   - role：principal_id 出现在令牌 roles 里（只作参考，仍受租户隔离约束）
func matchGrants(grants []Grant, p *principal.Principal, action string) (allowed, denied bool) {
	for _, g := range grants {
		if !strings.EqualFold(g.Action, action) {
			continue
		}
		if !grantMatches(g, p) {
			continue
		}
		if g.Effect == EffectDeny {
			denied = true
			continue
		}
		allowed = true
	}
	return allowed, denied
}

func grantMatches(g Grant, p *principal.Principal) bool {
	if p == nil {
		return false
	}
	switch strings.ToLower(g.PrincipalType) {
	case PrincipalUser, PrincipalService:
		return equalFold(g.PrincipalID, p.SubjectID)
	case PrincipalDepartment:
		return p.InDepartment(g.PrincipalID)
	case PrincipalTenant:
		return equalFold(g.PrincipalID, p.TenantID)
	case PrincipalRole:
		return p.HasRole(g.PrincipalID)
	}
	return false
}

var validPrincipalTypes = map[string]bool{
	PrincipalUser: true, PrincipalDepartment: true, PrincipalTenant: true,
	PrincipalRole: true, PrincipalService: true,
}
