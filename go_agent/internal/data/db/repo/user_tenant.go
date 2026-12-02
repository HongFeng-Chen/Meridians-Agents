package repo

// user_tenant.go 用户名册侧的资源授权校验器。
//
// 实现 biz/resource.UserTenantResolver：把资源 share 给某个用户前，
// 必须确认用户名册里「同租户 + 启用状态」确实有这个人。
// 身份本身仍来自 JWT，名册只回答「这个租户下该不该有这个人」，
// 两者职责分离（见 org 包注释）。

import (
	"context"
	"errors"

	"go_agent/internal/conf"
	"go_agent/internal/data/db"
	"go_agent/internal/data/db/models"

	"gorm.io/gorm"
)

// UserTenantLookup 用 users 表做资源授权的租户校验。
type UserTenantLookup struct {
	db *gorm.DB
}

// NewUserTenantLookup 构造校验器（不建表：users 表由 OrgRepo 负责迁移）。
func NewUserTenantLookup(_ *conf.Data, d *db.Data) *UserTenantLookup {
	return &UserTenantLookup{db: d.DB()}
}

// ExistsInTenant 判断 username 是否为 tenantID 下启用状态的成员。
func (l *UserTenantLookup) ExistsInTenant(ctx context.Context, tenantID, username string) (bool, error) {
	var row models.UserPO
	err := l.db.WithContext(ctx).
		Select("id").
		Where("tenant_id = ? AND username = ? AND status = ?", tenantID, username, "active").
		Limit(1).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
