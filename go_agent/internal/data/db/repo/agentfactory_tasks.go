package repo

import (
	"context"
	"errors"
	"fmt"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/data/db/models"
	"sort"
	"time"

	"gorm.io/gorm"
)

func (r *AgentFactoryRepo) CreateTask(ctx context.Context, t *agentfactory.Task) error {
	row := taskFromBiz(*t)
	row.CreatedAt = time.Now()
	if err := r.db.WithContext(ctx).Create(&row).Error; err != nil {
		return err
	}
	*t = taskToBiz(row)
	return nil
}

// SaveTask 全量保存（状态/进度/结果；事件流另行 Append）。
// 终态任务不允许留在任务池：直接走 FinishTask 迁移到历史表。
func (r *AgentFactoryRepo) SaveTask(ctx context.Context, t *agentfactory.Task) error {
	if agentfactory.IsTerminalStatus(t.Status) {
		return r.FinishTask(ctx, t)
	}
	row := taskFromBiz(*t)
	res := r.db.WithContext(ctx).Model(&models.AgentTaskPO{}).
		Where("id = ?", t.ID).
		Updates(taskSaveColumns(row))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return agentfactory.ErrTaskNotFound
	}
	return nil
}

// FinishTask 任务到达终态：同一事务内「更新任务池终态字段 → 复制进历史表 →
// 从任务池删除」，保证任一时刻任务只存在一张表中。
//
// 无源状态约束：只给「自己持有 running 的 worker」用（认领是原子的，写终态不会
// 与别人抢）；跨状态的迁移一律走 TransitionTask。
func (r *AgentFactoryRepo) FinishTask(ctx context.Context, t *agentfactory.Task) error {
	_, err := r.finishTask(ctx, t, nil)
	return err
}

// TransitionTask 条件迁移（CAS）：状态不匹配时一行都不改，返回 false。
// 终态走两表迁移；非终态只更新任务池。
func (r *AgentFactoryRepo) TransitionTask(ctx context.Context, id uint64, from []string, t *agentfactory.Task) (bool, error) {
	if !agentfactory.IsTerminalStatus(t.Status) {
		row := taskFromBiz(*t)
		q := r.db.WithContext(ctx).Model(&models.AgentTaskPO{}).Where("id = ?", id)
		if len(from) > 0 {
			q = q.Where("status IN ?", from)
		}
		res := q.Updates(taskUpdateColumns(row))
		if res.Error != nil {
			return false, res.Error
		}
		return res.RowsAffected == 1, nil
	}
	return r.finishTask(ctx, t, from)
}

// finishTask 终态迁移主体；from 非空时带源状态守卫（CAS）。
func (r *AgentFactoryRepo) finishTask(ctx context.Context, t *agentfactory.Task, from []string) (bool, error) {
	row := taskFromBiz(*t)
	finished := row.FinishedAt
	if finished == nil {
		now := time.Now()
		finished = &now
	}
	applied := true
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 先落任务池终态字段（库内数据为迁移源，避免依赖内存态）
		q := tx.Model(&models.AgentTaskPO{}).Where("id = ?", t.ID)
		if len(from) > 0 {
			q = q.Where("status IN ?", from)
		}
		cols := taskUpdateColumns(row)
		cols["finished_at"] = finished
		res := q.Updates(cols)
		if res.Error != nil {
			return res.Error
		}
		if len(from) > 0 && res.RowsAffected == 0 {
			// 状态已被别人改过（例如并发取消）：不动历史表，交回调用方重新决策
			applied = false
			return nil
		}
		var src models.AgentTaskPO
		if err := tx.First(&src, t.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				// 已迁移过（重试/并发终态写）：幂等成功
				return nil
			}
			return err
		}
		hist := taskToHistoryPO(src)
		hist.ArchivedAt = time.Now()
		if err := tx.Create(&hist).Error; err != nil {
			return err
		}
		// 物理删除：历史表已留全量副本，任务池只保留活跃任务保持精简
		return tx.Unscoped().Delete(&models.AgentTaskPO{}, t.ID).Error
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// ReviveTask 重试归档任务：同一事务内「插回任务池（重置 pending）+ 删历史」
func (r *AgentFactoryRepo) ReviveTask(ctx context.Context, t *agentfactory.Task) error {
	row := taskFromBiz(*t)
	row.Status = agentfactory.TaskPending
	row.Progress = 0
	row.Result = ""
	row.ErrorMsg = ""
	row.StartedAt = nil
	row.FinishedAt = nil
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 同 ID 插回任务池（沿用原 ID，trace 链路不断）
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		res := tx.Delete(&models.AgentTaskHistoryPO{}, t.ID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return agentfactory.ErrTaskNotFound // 历史表中已不存在（并发重试等）
		}
		return nil
	})
}

// ClaimTask 原子认领：pending → running，同时写入执行租约。
//
// 状态迁移与租约写入必须是同一条 UPDATE：分两步写会出现「状态已是 running、
// 租约还是空」的窗口，清扫协程在窗口里扫到就判定为失联并抢走任务。
func (r *AgentFactoryRepo) ClaimTask(ctx context.Context, id uint64, lease agentfactory.Lease) (bool, error) {
	now := time.Now()
	cols := map[string]any{
		"status":             agentfactory.TaskRunning,
		"next_attempt_at":    nil, // 已重新入队执行，退避计时结束
		"dead_letter_reason": "",
	}
	// started_at 只在为空时补：重试任务保留首次开始时间，耗时统计不被重置
	cols["started_at"] = gorm.Expr("COALESCE(started_at, ?)", now)
	if lease.Attempt > 0 {
		cols["attempt"] = lease.Attempt
	} else {
		cols["attempt"] = gorm.Expr("attempt + 1")
	}
	if lease.Owner != "" {
		cols["lease_owner"] = lease.Owner
		cols["lease_expires_at"] = nilIfZero(lease.ExpiresAt)
	}
	if !lease.Deadline.IsZero() {
		// 每次认领刷新截止时间：重试是新的执行窗口，不该继承上次的剩余时间
		cols["deadline_at"] = lease.Deadline
	}
	res := r.db.WithContext(ctx).Model(&models.AgentTaskPO{}).
		Where("id = ? AND status = ?", id, agentfactory.TaskPending).
		Updates(cols)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// RenewLease 续租：只有「仍在 running 且持有者是自己」才续得上。
// 返回 false 表示任务已被收回（执行体失联被清扫，或已落终态），
// 调用方必须停下来，否则会和接管者重复执行。
func (r *AgentFactoryRepo) RenewLease(ctx context.Context, id uint64, owner string, expiresAt time.Time) (bool, error) {
	q := r.db.WithContext(ctx).Model(&models.AgentTaskPO{}).
		Where("id = ? AND status = ?", id, agentfactory.TaskRunning)
	if owner != "" {
		q = q.Where("lease_owner = ?", owner)
	}
	res := q.Update("lease_expires_at", expiresAt)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// ListExpiredLeases 租约过期但仍处于 running 的任务（执行体失联）。
// 只认「有租约但已过期」：空租约代表历史数据或单机模式，不在自动回收范围内。
func (r *AgentFactoryRepo) ListExpiredLeases(ctx context.Context, now time.Time, limit int) ([]agentfactory.Task, error) {
	if limit <= 0 {
		limit = 200
	}
	var rows []models.AgentTaskPO
	err := r.db.WithContext(ctx).
		Where("status = ? AND lease_owner <> '' AND lease_expires_at IS NOT NULL AND lease_expires_at < ?",
			agentfactory.TaskRunning, now).
		Order("id ASC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]agentfactory.Task, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskToBiz(row))
	}
	return out, nil
}

// ListOverdueTasks 超过执行截止时间仍未收敛的 running 任务
func (r *AgentFactoryRepo) ListOverdueTasks(ctx context.Context, now time.Time, limit int) ([]agentfactory.Task, error) {
	if limit <= 0 {
		limit = 200
	}
	var rows []models.AgentTaskPO
	err := r.db.WithContext(ctx).
		Where("status = ? AND deadline_at IS NOT NULL AND deadline_at < ?", agentfactory.TaskRunning, now).
		Order("id ASC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]agentfactory.Task, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskToBiz(row))
	}
	return out, nil
}

// PromoteRetryWait 退避到期的 retry_wait 任务置回 pending，返回真正被置回的 ID。
//
// 只回写仍处于 retry_wait 的行（带状态守卫），并发取消的任务不会被「复活」。
// 返回前再查一次状态，保证调用方拿到的是「已经可以入队」的那些 ID。
func (r *AgentFactoryRepo) PromoteRetryWait(ctx context.Context, now time.Time, limit int) ([]uint64, error) {
	if limit <= 0 {
		limit = 200
	}
	var candidates []uint64
	if err := r.db.WithContext(ctx).Model(&models.AgentTaskPO{}).
		Where("status = ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?)", agentfactory.TaskRetryWait, now).
		Order("id ASC").Limit(limit).Pluck("id", &candidates).Error; err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if err := r.db.WithContext(ctx).Model(&models.AgentTaskPO{}).
		Where("id IN ? AND status = ?", candidates, agentfactory.TaskRetryWait).
		Updates(map[string]any{"status": agentfactory.TaskPending, "next_attempt_at": nil}).Error; err != nil {
		return nil, err
	}
	var promoted []uint64
	err := r.db.WithContext(ctx).Model(&models.AgentTaskPO{}).
		Where("id IN ? AND status = ?", candidates, agentfactory.TaskPending).
		Order("id ASC").Pluck("id", &promoted).Error
	return promoted, err
}

// ListDeadLetters 死信任务：已归档且写过死信原因，按 ID 倒序（最近的先看）
func (r *AgentFactoryRepo) ListDeadLetters(ctx context.Context, tenantID string, limit int) ([]agentfactory.Task, error) {
	if limit <= 0 {
		limit = 50
	}
	q := r.db.WithContext(ctx).Model(&models.AgentTaskHistoryPO{}).Where("dead_letter_reason <> ''")
	if tenantID != "" {
		q = q.Where("tenant_id = ?", tenantID)
	}
	var rows []models.AgentTaskHistoryPO
	if err := q.Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]agentfactory.Task, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskHistoryToBiz(row))
	}
	return out, nil
}

// ListTasks 任务列表：状态过滤决定查任务池还是历史表；
// 未指定状态时两表合并（按 ID 倒序，取前 limit 条）。
func (r *AgentFactoryRepo) ListTasks(ctx context.Context, f agentfactory.TaskFilter) ([]agentfactory.Task, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	switch {
	// 池内状态（pending / running / paused）→ 任务池表；
	// 终态 → 历史表。判断集中在 agentfactory.InPool，避免两处各写一份条件。
	case agentfactory.InPool(f.Status):
		return r.listPoolTasks(ctx, f, limit)
	case agentfactory.IsTerminalStatus(f.Status):
		return r.listHistoryTasks(ctx, f, limit)
	default:
		if f.Status != "" {
			return nil, fmt.Errorf("%w: 未知任务状态 %q", agentfactory.ErrInvalidTask, f.Status)
		}
		pool, err := r.listPoolTasks(ctx, f, limit)
		if err != nil {
			return nil, err
		}
		hist, err := r.listHistoryTasks(ctx, f, limit)
		if err != nil {
			return nil, err
		}
		merged := append(pool, hist...)
		sort.Slice(merged, func(i, j int) bool { return merged[i].ID > merged[j].ID })
		if len(merged) > limit {
			merged = merged[:limit]
		}
		return merged, nil
	}
}

func (r *AgentFactoryRepo) listPoolTasks(ctx context.Context, f agentfactory.TaskFilter, limit int) ([]agentfactory.Task, error) {
	q := r.db.WithContext(ctx).Model(&models.AgentTaskPO{})
	q = applyTaskFilter(q, f)
	var rows []models.AgentTaskPO
	if err := q.Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]agentfactory.Task, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskToBiz(row))
	}
	return out, nil
}

func (r *AgentFactoryRepo) listHistoryTasks(ctx context.Context, f agentfactory.TaskFilter, limit int) ([]agentfactory.Task, error) {
	q := r.db.WithContext(ctx).Model(&models.AgentTaskHistoryPO{})
	q = applyTaskFilter(q, f)
	var rows []models.AgentTaskHistoryPO
	if err := q.Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]agentfactory.Task, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskHistoryToBiz(row))
	}
	return out, nil
}

// GetTask 任务详情：先查任务池（活跃任务），未命中再查任务历史表
func (r *AgentFactoryRepo) GetTask(ctx context.Context, id uint64) (*agentfactory.Task, error) {
	var row models.AgentTaskPO
	err := r.db.WithContext(ctx).First(&row, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// 任务池未命中 → 历史表
		var hist models.AgentTaskHistoryPO
		err2 := r.db.WithContext(ctx).First(&hist, id).Error
		if errors.Is(err2, gorm.ErrRecordNotFound) {
			return nil, agentfactory.ErrTaskNotFound
		}
		if err2 != nil {
			return nil, err2
		}
		t := taskHistoryToBiz(hist)
		return &t, nil
	}
	if err != nil {
		return nil, err
	}
	t := taskToBiz(row)
	return &t, nil
}

// CountTasksByStatus 各状态任务数（任务池 + 任务历史合并）
func (r *AgentFactoryRepo) CountTasksByStatus(ctx context.Context) (map[string]int64, error) {
	var rows []struct {
		Status string `gorm:"column:status"`
		N      int64  `gorm:"column:n"`
	}
	err := r.db.WithContext(ctx).Model(&models.AgentTaskPO{}).
		Select("status, COUNT(*) AS n").
		Group("status").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	var histRows []struct {
		Status string `gorm:"column:status"`
		N      int64  `gorm:"column:n"`
	}
	err = r.db.WithContext(ctx).Model(&models.AgentTaskHistoryPO{}).
		Select("status, COUNT(*) AS n").
		Group("status").
		Scan(&histRows).Error
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows)+len(histRows))
	for _, row := range rows {
		out[row.Status] += row.N
	}
	for _, row := range histRows {
		out[row.Status] += row.N
	}
	return out, nil
}
