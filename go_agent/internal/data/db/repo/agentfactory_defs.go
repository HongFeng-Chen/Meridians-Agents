package repo

import (
	"context"
	"errors"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/data/db/models"
	"strings"
	"time"

	"gorm.io/gorm"
)

func (r *AgentFactoryRepo) ListDefs(ctx context.Context, f agentfactory.DefFilter) ([]agentfactory.AgentDef, error) {
	q := r.db.WithContext(ctx).Model(&models.AgentDefPO{})
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + escapeLike(kw) + "%"
		q = q.Where("(agent_key LIKE ? ESCAPE '\\\\' OR name LIKE ? ESCAPE '\\\\' OR description LIKE ? ESCAPE '\\\\')", like, like, like)
	}
	if src := strings.TrimSpace(f.Source); src != "" {
		q = q.Where("source = ?", src)
	}
	if f.Enabled != nil {
		q = q.Where("is_enabled = ?", *f.Enabled)
	}
	if len(f.IDs) > 0 {
		q = q.Where("id IN ?", f.IDs)
	}
	if f.TenantID != "" {
		q = q.Where("tenant_id = ?", f.TenantID)
	}
	if len(f.VisibleKeys) > 0 {
		q = q.Where("agent_key IN ?", f.VisibleKeys)
	} else if f.VisibleKeys != nil {
		// 显式传了空切片 = 当前用户没有任何可见 Agent，直接返回空（别退化成「不过滤 = 全部可见」）
		return []agentfactory.AgentDef{}, nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	var rows []models.AgentDefPO
	if err := q.Order("id ASC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]agentfactory.AgentDef, 0, len(rows))
	for _, row := range rows {
		out = append(out, defToBiz(row))
	}
	return out, nil
}

func (r *AgentFactoryRepo) GetDef(ctx context.Context, id uint64) (*agentfactory.AgentDef, error) {
	var row models.AgentDefPO
	err := r.db.WithContext(ctx).First(&row, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, agentfactory.ErrDefNotFound
	}
	if err != nil {
		return nil, err
	}
	def := defToBiz(row)
	return &def, nil
}

func (r *AgentFactoryRepo) GetDefByKey(ctx context.Context, key string) (*agentfactory.AgentDef, error) {
	var row models.AgentDefPO
	err := r.db.WithContext(ctx).Where("agent_key = ?", strings.TrimSpace(strings.ToLower(key))).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil // 不存在不是错误，调用方决定语义
	}
	if err != nil {
		return nil, err
	}
	def := defToBiz(row)
	return &def, nil
}

func (r *AgentFactoryRepo) CountDefs(ctx context.Context) (int64, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&models.AgentDefPO{}).Count(&n).Error
	return n, err
}

func (r *AgentFactoryRepo) CreateDef(ctx context.Context, def *agentfactory.AgentDef) error {
	row := defFromBiz(*def)
	now := time.Now()
	row.CreatedAt = now
	row.UpdatedAt = now
	if err := r.db.WithContext(ctx).Create(&row).Error; err != nil {
		return err
	}
	*def = defToBiz(row)
	return nil
}

func (r *AgentFactoryRepo) UpdateDef(ctx context.Context, def *agentfactory.AgentDef) error {
	row := defFromBiz(*def)
	row.UpdatedAt = time.Now()
	res := r.db.WithContext(ctx).Model(&models.AgentDefPO{}).
		Where("id = ?", def.ID).
		Updates(map[string]any{
			"agent_key":              row.AgentKey,
			"name":                   row.Name,
			"description":            row.Description,
			"system":                 row.System,
			"llm_model":              row.LLMModel,
			"llm_source":             row.LLMSource,
			"graph_type":             row.GraphType,
			"auto_compose":           row.AutoCompose,
			"capabilities":           row.Capabilities,
			"middlewares":            row.Middlewares,
			"max_turns":              row.MaxTurns,
			"role":                   row.Role,
			"orchestration":          row.Orchestration,
			"members":                row.Members,
			"flow_json":              row.Flow, // 注意：PO 列名是 flow_json（biz 字段叫 Flow），map 更新不走 gorm tag 映射，写错即 1054
			"supervisor_key":         row.SupervisorKey,
			"supervision_scope":      row.SupervisionScope,
			"risk_agent_key":         row.RiskAgentKey,
			"require_approval":       row.RequireApproval,
			"approval_timeout_hours": row.ApprovalTimeoutHours,
			"risk_pause_level":       row.RiskPauseLevel,
			"auto_run":               row.AutoRun,
			"cron_expr":              row.CronExpr,
			"cron_input":             row.CronInput,
			"next_run_at":            row.NextRunAt,
			"last_run_at":            row.LastRunAt,
			"is_sandbox":             row.Sandbox,
			"version":                row.Version,
			"is_vectorized":          row.Vectorized,
			"updated_at":             row.UpdatedAt,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return agentfactory.ErrDefNotFound
	}
	return nil
}

func (r *AgentFactoryRepo) DeleteDef(ctx context.Context, id uint64) error {
	res := r.db.WithContext(ctx).Delete(&models.AgentDefPO{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return agentfactory.ErrDefNotFound
	}
	return nil
}

func (r *AgentFactoryRepo) SetDefEnabled(ctx context.Context, id uint64, enabled bool) error {
	res := r.db.WithContext(ctx).Model(&models.AgentDefPO{}).
		Where("id = ?", id).
		Updates(map[string]any{"is_enabled": enabled, "updated_at": time.Now()})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return agentfactory.ErrDefNotFound
	}
	return nil
}

func (r *AgentFactoryRepo) MarkDefsVectorized(ctx context.Context, ids []uint64, ok bool) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&models.AgentDefPO{}).
		Where("id IN ?", ids).
		Update("is_vectorized", ok).Error
}

func defToBiz(row models.AgentDefPO) agentfactory.AgentDef {
	return agentfactory.AgentDef{
		ID:                   row.ID,
		AgentKey:             row.AgentKey,
		Name:                 row.Name,
		Description:          row.Description,
		System:               row.System,
		LLMModel:             row.LLMModel,
		LLMSource:            row.LLMSource,
		GraphType:            row.GraphType,
		AutoCompose:          row.AutoCompose,
		Capabilities:         decodeStrings(row.Capabilities),
		Middlewares:          decodeStrings(row.Middlewares),
		MaxTurns:             row.MaxTurns,
		Sandbox:              row.Sandbox,
		Source:               row.Source,
		Version:              row.Version,
		Enabled:              row.Enabled,
		Vectorized:           row.Vectorized,
		OwnerID:              row.OwnerID,
		TenantID:             row.TenantID,
		Role:                 row.Role,
		Orchestration:        row.Orchestration,
		Members:              decodeStrings(row.Members),
		Flow:                 row.Flow,
		SupervisorKey:        row.SupervisorKey,
		SupervisionScope:     decodeStrings(row.SupervisionScope),
		RiskAgentKey:         row.RiskAgentKey,
		RequireApproval:      decodeStrings(row.RequireApproval),
		ApprovalTimeoutHours: row.ApprovalTimeoutHours,
		RiskPauseLevel:       row.RiskPauseLevel,
		AutoRun:              row.AutoRun,
		CronExpr:             row.CronExpr,
		CronInput:            row.CronInput,
		NextRunAt:            timeOrZero(row.NextRunAt),
		LastRunAt:            timeOrZero(row.LastRunAt),
		CreatedAt:            row.CreatedAt,
		UpdatedAt:            row.UpdatedAt,
	}
}

func defFromBiz(d agentfactory.AgentDef) models.AgentDefPO {
	return models.AgentDefPO{
		ID:                   d.ID,
		AgentKey:             d.AgentKey,
		Name:                 d.Name,
		Description:          d.Description,
		System:               d.System,
		LLMModel:             d.LLMModel,
		LLMSource:            d.LLMSource,
		GraphType:            d.GraphType,
		AutoCompose:          d.AutoCompose,
		Capabilities:         encodeStrings(d.Capabilities),
		Middlewares:          encodeStrings(d.Middlewares),
		MaxTurns:             d.MaxTurns,
		Sandbox:              d.Sandbox,
		Source:               d.Source,
		Version:              d.Version,
		Enabled:              d.Enabled,
		Vectorized:           d.Vectorized,
		OwnerID:              d.OwnerID,
		TenantID:             d.TenantID,
		Role:                 d.Role,
		Orchestration:        d.Orchestration,
		Members:              encodeStrings(d.Members),
		Flow:                 d.Flow,
		SupervisorKey:        d.SupervisorKey,
		SupervisionScope:     encodeStrings(d.SupervisionScope),
		RiskAgentKey:         d.RiskAgentKey,
		RequireApproval:      encodeStrings(d.RequireApproval),
		ApprovalTimeoutHours: d.ApprovalTimeoutHours,
		RiskPauseLevel:       orDefault(d.RiskPauseLevel, "none"),
		AutoRun:              d.AutoRun,
		CronExpr:             d.CronExpr,
		CronInput:            d.CronInput,
		NextRunAt:            nilIfZero(d.NextRunAt),
		LastRunAt:            nilIfZero(d.LastRunAt),
	}
}

// UpdateDefSchedule 只更新调度字段（下次/上次运行时间），不推进定义版本
func (r *AgentFactoryRepo) UpdateDefSchedule(ctx context.Context, id uint64, next, last time.Time) error {
	updates := map[string]any{"next_run_at": nil, "last_run_at": nil}
	if !next.IsZero() {
		updates["next_run_at"] = next
	}
	if !last.IsZero() {
		updates["last_run_at"] = last
	}
	return r.db.WithContext(ctx).Model(&models.AgentDefPO{}).
		Where("id = ?", id).
		Updates(updates).Error
}
