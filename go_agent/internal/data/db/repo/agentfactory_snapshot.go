package repo

import (
	"context"
	"errors"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/data/db/models"
	"time"

	"gorm.io/gorm"
)

// CreateSnapshot 追加一条快照（只增不改：没有 Update/Delete 方法）
func (r *AgentFactoryRepo) CreateSnapshot(ctx context.Context, snap *agentfactory.Snapshot) error {
	row := models.AgentSnapshotPO{
		AgentDefID: snap.AgentDefID,
		AgentKey:   snap.AgentKey,
		Version:    snap.Version,
		Checksum:   snap.Checksum,
		Config:     snap.Config,
		Deps:       snap.Deps,
		CreatedAt:  snap.CreatedAt,
	}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now()
	}
	if err := r.db.WithContext(ctx).Create(&row).Error; err != nil {
		return err
	}
	snap.ID = row.ID
	snap.CreatedAt = row.CreatedAt
	return nil
}

// GetSnapshot 按 ID 取快照；不存在返回 (nil, nil)
func (r *AgentFactoryRepo) GetSnapshot(ctx context.Context, id uint64) (*agentfactory.Snapshot, error) {
	var row models.AgentSnapshotPO
	err := r.db.WithContext(ctx).First(&row, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return snapshotToBiz(row), nil
}

// LatestSnapshot 最新一条快照（按自增 ID 倒序：Version 可能相同，ID 才是写入顺序）
func (r *AgentFactoryRepo) LatestSnapshot(ctx context.Context, agentDefID uint64) (*agentfactory.Snapshot, error) {
	var row models.AgentSnapshotPO
	err := r.db.WithContext(ctx).
		Where("agent_def_id = ?", agentDefID).
		Order("id DESC").First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return snapshotToBiz(row), nil
}

// ListSnapshots 快照列表（新的在前）
func (r *AgentFactoryRepo) ListSnapshots(ctx context.Context, agentDefID uint64, limit int) ([]agentfactory.Snapshot, error) {
	if limit <= 0 {
		limit = 20
	}
	var rows []models.AgentSnapshotPO
	if err := r.db.WithContext(ctx).
		Where("agent_def_id = ?", agentDefID).
		Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]agentfactory.Snapshot, 0, len(rows))
	for _, row := range rows {
		out = append(out, *snapshotToBiz(row))
	}
	return out, nil
}

// snapshotToBiz 行 → DO
func snapshotToBiz(row models.AgentSnapshotPO) *agentfactory.Snapshot {
	return &agentfactory.Snapshot{
		ID:         row.ID,
		AgentDefID: row.AgentDefID,
		AgentKey:   row.AgentKey,
		Version:    row.Version,
		Checksum:   row.Checksum,
		Config:     row.Config,
		Deps:       row.Deps,
		CreatedAt:  row.CreatedAt,
	}
}
