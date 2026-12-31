package space

import (
	"context"
	"errors"
	"fmt"
	"go_agent/internal/pkg/authz"
	"go_agent/internal/pkg/identity"
	"go_agent/internal/pkg/principal"
	"strings"
)

// Grant 显式共享空间。
func (u *UseCase) Grant(ctx context.Context, p *principal.Principal, spaceID, principalType, principalID string, actions []string) (*Share, error) {
	s, err := u.repo.Get(ctx, strings.TrimSpace(spaceID))
	if err != nil {
		return nil, err
	}
	if err := u.authorizeManage(ctx, p, s); err != nil {
		return nil, err
	}
	pt := strings.ToLower(strings.TrimSpace(principalType))
	if !validPrincipalTypes[pt] {
		return nil, fmt.Errorf("%w: 未知主体类型 %q", ErrInvalid, pt)
	}
	pid := strings.TrimSpace(principalID)
	if pid == "" {
		return nil, fmt.Errorf("%w: 主体 ID 不能为空", ErrInvalid)
	}
	// 跨租户共享：只允许平台空间显式授给其他租户，且必须平台管理员操作
	if pt == PrincipalTenant && pid != s.TenantID && !p.Admin {
		return nil, fmt.Errorf("%w: 不能跨租户共享", ErrForbidden)
	}
	acts := normalizeActions(actions)
	if len(acts) == 0 {
		return nil, fmt.Errorf("%w: 至少指定一个动作", ErrInvalid)
	}
	sh := &Share{
		SpaceID:       s.SpaceID,
		PrincipalType: pt,
		PrincipalID:   pid,
		Actions:       acts,
		CreatedAt:     u.now(),
	}
	if err := u.repo.AddShare(ctx, sh); err != nil {
		return nil, err
	}
	return sh, nil
}

// Revoke 撤销共享。
func (u *UseCase) Revoke(ctx context.Context, p *principal.Principal, shareID uint64) error {
	// 仓储按 id 删除，权限校验依赖所属空间：先取共享再判空间管理权
	sh, err := u.repo.GetShare(ctx, shareID)
	if err != nil {
		return err
	}
	sp, err := u.repo.Get(ctx, sh.SpaceID)
	if err != nil {
		return err
	}
	if err := u.authorizeManage(ctx, p, sp); err != nil {
		return err
	}
	return u.repo.DeleteShare(ctx, shareID)
}

// Shares 列出空间的显式共享。
func (u *UseCase) Shares(ctx context.Context, p *principal.Principal, spaceID string) ([]Share, error) {
	s, err := u.repo.Get(ctx, strings.TrimSpace(spaceID))
	if err != nil {
		return nil, err
	}
	if err := u.authorizeManage(ctx, p, s); err != nil {
		return nil, err
	}
	return u.repo.ListShares(ctx, s.SpaceID)
}

// CanAccess 当前身份能否访问某个空间（读语义）。
func (u *UseCase) CanAccess(ctx context.Context, p *principal.Principal, spaceID string) (bool, error) {
	ids, err := u.AllowedSpaceIDs(ctx, p)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if id == spaceID {
			return true, nil
		}
	}
	return false, nil
}

// CanManage 当前身份是否可管理空间（建子空间 / 改名 / 移动 / 授权 / 往空间里放文档）。
//
// 与 authorizeManage 同一口径：管理员、空间 owner、对应层级的配置权限，
// 或持有显式共享的 manage_permission 动作。返回 (false, nil) 表示明确无权，
// 返回非 nil error 表示判定过程本身失败（存储抖动等），调用方应报错而不是放行。
func (u *UseCase) CanManage(ctx context.Context, p *principal.Principal, spaceID string) (bool, error) {
	s, err := u.repo.Get(ctx, strings.TrimSpace(spaceID))
	if err != nil {
		return false, err
	}
	if s == nil {
		return false, ErrNotFound
	}
	if err := u.authorizeManage(ctx, p, s); err != nil {
		if errors.Is(err, ErrForbidden) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// AllowedSpaceIDs 计算当前身份可见的空间集合。
//
// 组成（并集，去重）：
//
//  1. 平台公共空间（platform 及 inherit 子空间）——所有租户可见
//  2. 本租户根空间 + 其下 inherit 链上的子空间
//  3. 本人所属部门的部门空间 + inherit 子空间
//  4. 本人的个人空间
//  5. 显式共享给本人 / 部门 / 租户 / 角色 / 服务的空间 + inherit 子空间
//
// 注意 restricted / isolated 的子空间不会被父空间的授权带进来。
func (u *UseCase) AllowedSpaceIDs(ctx context.Context, p *principal.Principal) ([]string, error) {
	if p == nil {
		return nil, nil
	}
	all, err := u.repo.ListByTenant(ctx, p.TenantID)
	if err != nil {
		return nil, err
	}
	if platforms, err := u.repo.ListByTenant(ctx, ""); err == nil {
		all = append(all, platforms...)
	}
	byID := make(map[string]Space, len(all))
	children := make(map[string][]Space, len(all))
	for _, s := range all {
		byID[s.SpaceID] = s
		if s.ParentSpaceID != "" {
			children[s.ParentSpaceID] = append(children[s.ParentSpaceID], s)
		}
	}

	seed := map[string]bool{}
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := byID[id]; ok {
			seed[id] = true
		}
	}

	// 个人空间是「隐式单位」：isolated、随用随建，不要求 knowledge_spaces 里
	// 真有一行（EnsureDefaults 只是迁移期的落库动作）。这里必须无条件把本人
	// 个人空间算进可见集合——否则「入库先写了 space_id、个人空间行还没建」时，
	// 该文档会从检索白名单里凭空消失（实时库双索引冒烟实测踩过）。
	// 它不出现在 byID 里也不会被误展开：walk 只沿 children 走，没有子节点。
	if p != nil && p.SubjectID != "" {
		seed[PersonalSpaceID(p.TenantID, p.SubjectID)] = true
	}

	for _, s := range all {
		switch s.SpaceType {
		case TypePlatform:
			// 平台空间对所有租户可见（平台公共知识）
			add(s.SpaceID)
		case TypeTenant:
			if s.TenantID == p.TenantID {
				add(s.SpaceID)
			}
		case TypeDepartment:
			if s.TenantID == p.TenantID && (s.OwnerID == "" || p.InDepartment(s.OwnerID) || p.Admin) {
				add(s.SpaceID)
			}
		case TypePersonal:
			if s.TenantID == p.TenantID && s.OwnerID == p.SubjectID {
				add(s.SpaceID)
			}
		}
		// 归属人始终能看到自己创建的空间
		if s.OwnerID != "" && s.OwnerID == p.SubjectID {
			add(s.SpaceID)
		}
	}

	refs := []PrincipalRef{
		{Type: PrincipalUser, ID: p.SubjectID},
		{Type: PrincipalTenant, ID: p.TenantID},
	}
	for _, d := range p.DepartmentIDs {
		refs = append(refs, PrincipalRef{Type: PrincipalDepartment, ID: d})
	}
	for _, r := range p.Roles {
		refs = append(refs, PrincipalRef{Type: PrincipalRole, ID: r})
	}
	if shares, err := u.repo.ListSharesForTenant(ctx, p.TenantID, refs); err == nil {
		for _, sh := range shares {
			add(sh.SpaceID)
		}
	}

	// 向下展开 inherit 链：restricted / isolated 不再向下传递
	out := map[string]bool{}
	var walk func(id string)
	walk = func(id string) {
		if out[id] {
			return
		}
		out[id] = true
		for _, child := range children[id] {
			if child.InheritanceMode == InheritInherit {
				walk(child.SpaceID)
			}
		}
	}
	for id := range seed {
		walk(id)
	}
	ids := make([]string, 0, len(out))
	for id := range out {
		ids = append(ids, id)
	}
	return ids, nil
}

func (u *UseCase) authorizeCreate(ctx context.Context, p *principal.Principal, typ string) error {
	switch typ {
	case TypePlatform:
		if !authz.Allowed(ctx, authz.PermPlatformConfig) && !p.Admin {
			return fmt.Errorf("%w: 创建平台空间需要平台管理员", ErrForbidden)
		}
	case TypeTenant, TypeDepartment, TypeCustom:
		if !authz.Allowed(ctx, authz.PermTenantManage) && !p.Admin {
			return fmt.Errorf("%w: 创建租户/部门空间需要租户管理员", ErrForbidden)
		}
	case TypePersonal:
		// 个人空间只能给自己建（owner 校验在 Create 里）
	}
	return nil
}

func (u *UseCase) authorizeManage(ctx context.Context, p *principal.Principal, s *Space) error {
	if p == nil || s == nil {
		return ErrForbidden
	}
	if p.Admin || (s.OwnerID != "" && s.OwnerID == p.SubjectID) {
		return nil
	}
	switch s.SpaceType {
	case TypePlatform:
		if authz.Allowed(ctx, authz.PermPlatformConfig) {
			return nil
		}
	case TypeTenant, TypeDepartment, TypeCustom:
		if s.TenantID == p.TenantID && authz.Allowed(ctx, authz.PermTenantManage) {
			return nil
		}
	}
	// 显式 shared 且带 manage 动作
	refs := []PrincipalRef{{Type: PrincipalUser, ID: p.SubjectID}, {Type: PrincipalTenant, ID: p.TenantID}}
	for _, d := range p.DepartmentIDs {
		refs = append(refs, PrincipalRef{Type: PrincipalDepartment, ID: d})
	}
	shares, err := u.repo.ListSharesForTenant(ctx, p.TenantID, refs)
	if err == nil {
		for _, sh := range shares {
			if sh.SpaceID == s.SpaceID && hasAction(sh.Actions, "manage_permission") {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: 需要空间管理权限", ErrForbidden)
}

func normalizeActions(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, a := range in {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	return out
}

func hasAction(actions []string, want string) bool {
	for _, a := range actions {
		if strings.EqualFold(strings.TrimSpace(a), want) {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// joinPath 拼接物化路径，避免根节点（path 为空）拼出以 "/" 开头的路径。
// 路径里的每一段都是 space_id，不含空串，因此不需要处理重复分隔符。
func joinPath(parentPath, parentID string) string {
	parentPath = strings.Trim(parentPath, "/")
	parentID = strings.TrimSpace(parentID)
	if parentID == "" {
		return parentPath
	}
	if parentPath == "" {
		return parentID
	}
	return parentPath + "/" + parentID
}

// DevPrincipal 开发态身份（无认证时用于确保默认空间），仅测试与迁移脚本使用。
func DevPrincipal(ctx context.Context) *principal.Principal {
	return principal.FromIdentity(identity.From(ctx))
}
