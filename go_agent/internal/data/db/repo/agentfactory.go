package repo

// agentfactory MySQL 仓储：Agent 定义 / 任务 / 事件。
//
// 约定同 mcp.go：JSON 列空集合必须写 `[]` / `{}`（MySQL JSON 列拒收空串）、
// NotFound 哨兵错误映射、软删除。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/conf"
	"go_agent/internal/data/db"
	"go_agent/internal/data/db/models"
)

var _ agentfactory.Repo = (*AgentFactoryRepo)(nil)

type AgentFactoryRepo struct {
	db *gorm.DB
}

func NewAgentFactoryRepo(c *conf.Data, d *db.Data) (agentfactory.Repo, error) {
	r := &AgentFactoryRepo{db: d.DB()}
	if c.GetDatabase().GetAutoMigrate() {
		if err := r.db.AutoMigrate(
			&models.AgentDefPO{},
			&models.AgentTaskPO{},
			&models.AgentTaskHistoryPO{},
			&models.AgentTaskEventPO{},
			&models.AgentTaskCheckpointPO{},
			&models.WorkerInstancePO{},
			&models.AgentSnapshotPO{},
		); err != nil {
			return nil, fmt.Errorf("迁移 agentfactory 表: %w", err)
		}
	}
	// 一次性回填：把历史版本遗留在任务池中的终态任务迁入历史表（幂等）
	if err := r.backfillHistory(context.Background()); err != nil {
		return nil, fmt.Errorf("回填任务历史表: %w", err)
	}
	return r, nil
}

// ———— Agent 定义 ————

// —— Agent 配置快照 ——

// ———— 任务 ————

// tenantOr 归属租户兜底：空值落 'public'（与 identity.DefaultTenant 一致）
func tenantOr(v string) string {
	if strings.TrimSpace(v) == "" {
		return "public"
	}
	return v
}

// applyTaskFilter 列表过滤条件（任务池与历史表同构列）
func applyTaskFilter(q *gorm.DB, f agentfactory.TaskFilter) *gorm.DB {
	if f.AgentDefID > 0 {
		q = q.Where("agent_def_id = ?", f.AgentDefID)
	}
	if key := strings.TrimSpace(f.AgentKey); key != "" {
		q = q.Where("agent_key = ?", strings.ToLower(key))
	}
	if f.ParentTaskID > 0 {
		q = q.Where("parent_task_id = ?", f.ParentTaskID)
	}
	if f.RootOnly {
		q = q.Where("parent_task_id = 0")
	}
	if cid := strings.TrimSpace(f.ConvID); cid != "" {
		q = q.Where("conv_id = ?", cid)
	}
	// 状态过滤：status 只在 ListTasks 入口用于选池表/历史表，表内同样要按状态
	// 精确过滤——否则「查 paused」会把 running/pending/retry_wait 全部捞出来，
	// 会话审批卡等调用方就会把正在执行的任务误当成待审批（历史 bug）。
	if st := strings.TrimSpace(f.Status); st != "" {
		q = q.Where("status = ?", st)
	}
	// 租户隔离：非空时只返回本租户的任务。租户是硬条件（跨租户同 user_id 也不可见）。
	if tid := strings.TrimSpace(f.TenantID); tid != "" {
		q = q.Where("tenant_id = ?", tid)
	}
	// 用户隔离：非空时只返回归属该用户的任务（任务中心按登录用户过滤）
	if uid := strings.TrimSpace(f.UserID); uid != "" {
		q = q.Where("user_id = ?", uid)
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + escapeLike(kw) + "%"
		q = q.Where("(title LIKE ? ESCAPE '\\\\' OR input LIKE ? ESCAPE '\\\\' OR agent_key LIKE ? ESCAPE '\\\\')", like, like, like)
	}
	return q
}

// ———— 事件（trace） ————

// ———— DO ↔ PO 转换 ————

// timeOrZero 数据库 NULL → 零值时间
func timeOrZero(p *time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	return *p
}

// nilIfZero 零值时间 → 数据库 NULL（MySQL 拒收零值 datetime）
func nilIfZero(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// orDefault 空串兜底（domain → PO 的枚举字段默认值）
func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// ———— checkpoint（步骤级快照，O2） ————
