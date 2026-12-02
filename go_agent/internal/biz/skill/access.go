package skill

// 技能的资源级访问控制。
//
// 设计与 biz/mcp/access.go 同构（避免 biz 层之间编译期耦合）：
//   - 授权锚点是「技能」，resource_id 约定 skill:<name>。name 是稳定锚点：
//     技能没有改名操作，重装同名技能不会换锚点（归属在 upsert 中保留）。
//   - Access 由外部（data 层适配器）绑定 resource.UseCase 后注入；nil 表示
//     未启用访问控制（兼容历史数据与系统内部调用）。
//   - 「未登记 → 放行」是刻意的兼容策略：历史安装的技能没有归属记录，
//     不能因为接入授权就被一刀切拒绝。只有显式登记过归属的技能才进入判定。
//
// 调用方：
//   - Install/InstallFromHub/ImportFromURL → Register 登记归属（当前用户 + 当前租户）
//   - List                                 → accessibleSkillNames 收敛可见技能（目录检索）
//   - UseSkill / 任务执行 skillCapability  → CanUse 执行前判权
//   - Uninstall                            → Unregister 注销资源（共享授权随技能一起清理）

import (
	"context"
	"strings"

	"go_agent/internal/pkg/principal"
)

// SkillAccess 技能资源访问控制端口。
type SkillAccess interface {
	// Register 登记技能归属：owner=当前用户，tenant=当前租户。
	// 已登记（如重装升级）与系统内部调用应跳过，返回 (false, nil)。
	Register(ctx context.Context, p *principal.Principal, skillName string) (bool, error)

	// Unregister 注销技能资源（连同共享授权）。
	Unregister(ctx context.Context, skillName string) error

	// CanUse 判断当前身份能否使用某技能（read + execute 都要过）。
	// 未登记的技能返回 true（兼容放行）。
	CanUse(ctx context.Context, p *principal.Principal, skillName string) (bool, error)
}

// SkillResourceID 技能资源 ID 约定（共享 API 与运行时判权共用）。
func SkillResourceID(skillName string) string { return "skill:" + strings.TrimSpace(skillName) }

// AccessChecker 执行闸门的窄接口：调用方（agentfactory 等）持有的是 SkillPort，
// 通过类型断言拿到判权能力，避免 SkillPort 本身膨胀。
type AccessChecker interface {
	CanUse(ctx context.Context, p *principal.Principal, skillName string) (bool, error)
}

// CanUse 判断当前身份能否使用技能（read + execute 都要过；未登记兼容放行）。
func (u *UseCase) CanUse(ctx context.Context, p *principal.Principal, skillName string) (bool, error) {
	if u.access == nil {
		return true, nil
	}
	return u.access.CanUse(ctx, p, skillName)
}

// SetSkillAccess 注入访问控制端口（wire 装配时调用；nil = 关闭访问控制）。
func (u *UseCase) SetSkillAccess(a SkillAccess) { u.access = a }

// accessibleSkillNames 返回当前身份可访问的技能名集合。
// access=nil 时返回 nil（表示不过滤）。技能数量有界（个位数到几百），
// 逐个 CanUse 判定比拼 SQL 更不容易出错（与 mcp.accessibleServerIDs 同策略）。
func (u *UseCase) accessibleSkillNames(ctx context.Context) (map[string]bool, error) {
	if u.access == nil {
		return nil, nil
	}
	list, err := u.repo.List(ctx, Filter{Limit: 10000})
	if err != nil {
		return nil, err
	}
	p := principal.From(ctx)
	// 平台管理员拥有全量视角：不做收敛（否则管理面会漏掉他人安装的技能）。
	if p != nil && p.Admin {
		return nil, nil
	}
	allowed := make(map[string]bool, len(list))
	for i := range list {
		ok, err := u.access.CanUse(ctx, p, list[i].Name)
		if err != nil {
			// 判权存储故障：保守拒绝该技能（与 agentfactory 运行时同策略）
			continue
		}
		if ok {
			allowed[list[i].Name] = true
		}
	}
	return allowed, nil
}

// filterSkillsByAccess 按可访问技能集合过滤；allowed=nil 表示不过滤。
func filterSkillsByAccess(skills []Skill, allowed map[string]bool) []Skill {
	if allowed == nil {
		return skills
	}
	out := make([]Skill, 0, len(skills))
	for i := range skills {
		if allowed[skills[i].Name] {
			out = append(out, skills[i])
		}
	}
	return out
}

// registerInstalled 登记新装技能的归属；登记失败回滚（删库 + 删落盘目录），
// 避免留下无法共享的孤儿技能。
func (u *UseCase) registerInstalled(ctx context.Context, name string) error {
	if u.access == nil {
		return nil
	}
	if _, err := u.access.Register(ctx, principal.From(ctx), name); err != nil {
		_ = u.repo.Delete(ctx, name)
		u.removeDir(name)
		return err
	}
	return nil
}

// applyOwnership 把当前身份写入技能归属（安装时调用）。
// 系统内部调用（default 身份）落 default/public，由 access.Register 决定是否跳过登记。
// upsert 的 DoUpdates 不含 owner/tenant 列：重装升级不会改写已有归属。
func (u *UseCase) applyOwnership(ctx context.Context, s *Skill) {
	if s == nil {
		return
	}
	p := principal.From(ctx)
	ownerID, tenantID := "default", "public"
	if p != nil && strings.TrimSpace(p.SubjectID) != "" {
		ownerID = p.SubjectID
		if strings.TrimSpace(p.TenantID) != "" {
			tenantID = p.TenantID
		}
	}
	s.OwnerID = ownerID
	s.TenantID = tenantID
}
