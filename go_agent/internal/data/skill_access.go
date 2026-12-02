package data

// 技能资源访问控制适配器：把 resource.UseCase 绑定到 biz/skill.SkillAccess 端口。
//
// 放在 data 层是为了不让 biz/skill 直接依赖 biz/resource（与 mcp_access.go 同构，
// 保持 biz 层之间低耦合）。

import (
	"context"
	"fmt"
	"strings"

	"go_agent/internal/biz/resource"
	"go_agent/internal/biz/skill"
	"go_agent/internal/pkg/principal"
)

// skillAccess 实现 skill.SkillAccess。
type skillAccess struct {
	res *resource.UseCase
}

var _ skill.SkillAccess = (*skillAccess)(nil)

// NewSkillAccess 构造访问控制适配器。
func NewSkillAccess(res *resource.UseCase) skill.SkillAccess {
	return &skillAccess{res: res}
}

// Register 登记技能归属。系统内部调用（default 身份）不登记，保持兼容放行；
// 历史同名资源（如重装升级）不重复登记，归属保持不变。
// 返回 bool 表示是否实际登记。
func (a *skillAccess) Register(ctx context.Context, p *principal.Principal, skillName string) (bool, error) {
	if a.res == nil || p == nil {
		return false, nil
	}
	// 缺省身份（无认证的内部调用）：不登记，保持兼容放行。
	// 否则 owner=default 会让除 default 外的所有人都用不了这个技能。
	if strings.TrimSpace(p.SubjectID) == "" || strings.TrimSpace(p.SubjectID) == "default" {
		return false, nil
	}
	rid := skill.SkillResourceID(skillName)
	// 历史同名资源（如手工登记过 / 重装升级）不重复登记；重复登记会返回 ErrConflict。
	if registered, err := a.res.Registered(ctx, rid); err != nil {
		return false, err
	} else if registered {
		return false, nil
	}
	_, err := a.res.Register(ctx, p, &resource.Resource{
		ResourceID:   rid,
		ResourceType: resource.TypeSkill,
		Name:         skillName,
		Visibility:   resource.VisibilityPrivate, // 默认仅归属人可见，共享靠显式 Grant
	})
	if err != nil {
		return false, fmt.Errorf("登记技能资源失败: %w", err)
	}
	return true, nil
}

// Unregister 注销技能资源（连同共享授权，由 resource 仓储级联删除 grant）。
func (a *skillAccess) Unregister(ctx context.Context, skillName string) error {
	if a.res == nil {
		return nil
	}
	rid := skill.SkillResourceID(skillName)
	registered, err := a.res.Registered(ctx, rid)
	if err != nil || !registered {
		return err // 未登记（历史技能）无需注销
	}
	p := principal.From(ctx)
	if err := a.res.Delete(ctx, p, rid); err != nil {
		return err
	}
	return nil
}

// CanUse 判断当前身份能否使用某技能。
// 未登记技能（历史技能）兼容放行；已登记技能要求 read + execute 都通过。
func (a *skillAccess) CanUse(ctx context.Context, p *principal.Principal, skillName string) (bool, error) {
	if a.res == nil || p == nil {
		return true, nil // 未启用访问控制：全放行
	}
	rid := skill.SkillResourceID(skillName)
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
