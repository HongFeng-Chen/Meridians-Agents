package repo

import (
	"context"
	"errors"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/data/db/models"
	"time"

	"gorm.io/gorm"
)

func (r *AgentFactoryRepo) AddEvent(ctx context.Context, e *agentfactory.TaskEvent) error {
	row := models.AgentTaskEventPO{
		TaskID:    e.TaskID,
		Turn:      e.Turn,
		Type:      e.Type,
		Payload:   e.Payload,
		CreatedAt: time.Now(),
	}
	if err := r.db.WithContext(ctx).Create(&row).Error; err != nil {
		return err
	}
	e.ID = row.ID
	return nil
}

func (r *AgentFactoryRepo) ListEvents(ctx context.Context, taskID uint64, limit int) ([]agentfactory.TaskEvent, error) {
	var rows []models.AgentTaskEventPO
	if err := r.db.WithContext(ctx).
		Where("task_id = ?", taskID).
		Order("id ASC").Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]agentfactory.TaskEvent, 0, len(rows))
	for _, row := range rows {
		out = append(out, agentfactory.TaskEvent{
			ID:        row.ID,
			TaskID:    row.TaskID,
			Turn:      row.Turn,
			Type:      row.Type,
			Payload:   row.Payload,
			CreatedAt: row.CreatedAt,
		})
	}
	return out, nil
}

// backfillHistory 启动回填：把任务池中遗留的终态任务迁入历史表。
// 历史版本（单表时代）的 succeeded/failed/canceled 任务在此归档，幂等。
func (r *AgentFactoryRepo) backfillHistory(ctx context.Context) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []models.AgentTaskPO
		if err := tx.Where("status IN ?", []string{
			agentfactory.TaskSucceeded, agentfactory.TaskFailed, agentfactory.TaskCanceled,
		}).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, src := range rows {
			hist := taskToHistoryPO(src)
			hist.ArchivedAt = time.Now()
			if err := tx.Create(&hist).Error; err != nil {
				return err
			}
			if err := tx.Unscoped().Delete(&models.AgentTaskPO{}, src.ID).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *AgentFactoryRepo) SaveCheckpoint(ctx context.Context, cp *agentfactory.TaskCheckpoint) error {
	row := models.AgentTaskCheckpointPO{
		TaskID:    cp.TaskID,
		Seq:       cp.Seq,
		GraphType: cp.GraphType,
		Cursor:    cp.Cursor,
		State:     cp.State,
		Tokens:    cp.Tokens,
		CreatedAt: time.Now(),
	}
	if err := r.db.WithContext(ctx).Create(&row).Error; err != nil {
		return err
	}
	cp.ID = row.ID
	return nil
}

func (r *AgentFactoryRepo) LatestCheckpoint(ctx context.Context, taskID uint64) (*agentfactory.TaskCheckpoint, error) {
	var row models.AgentTaskCheckpointPO
	err := r.db.WithContext(ctx).
		Where("task_id = ?", taskID).
		Order("id DESC").First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &agentfactory.TaskCheckpoint{
		ID:        row.ID,
		TaskID:    row.TaskID,
		Seq:       row.Seq,
		GraphType: row.GraphType,
		Cursor:    row.Cursor,
		State:     row.State,
		Tokens:    row.Tokens,
		CreatedAt: row.CreatedAt,
	}, nil
}

func (r *AgentFactoryRepo) TrimCheckpoints(ctx context.Context, taskID uint64, keep int) error {
	// 只保留最近 keep 条（按自增 ID）；keep=0 全删（重试/驳回清空）
	var keepIDs []uint64
	if keep > 0 {
		if err := r.db.WithContext(ctx).Model(&models.AgentTaskCheckpointPO{}).
			Where("task_id = ?", taskID).
			Order("id DESC").Limit(keep).
			Pluck("id", &keepIDs).Error; err != nil {
			return err
		}
	}
	del := r.db.WithContext(ctx).Where("task_id = ?", taskID)
	if len(keepIDs) > 0 {
		del = del.Where("id NOT IN ?", keepIDs)
	}
	if err := del.Delete(&models.AgentTaskCheckpointPO{}).Error; err != nil {
		return err
	}
	return nil
}
