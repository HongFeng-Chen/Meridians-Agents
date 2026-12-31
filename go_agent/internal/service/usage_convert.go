package service

// 成本中心领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运，记账身份与聚合规则留在 internal/biz/usage。

import (
	usagev1 "go_agent/api/usage/v1"
	"go_agent/internal/biz/usage"
)

func toUsageRecord(r *usage.Record) *usagev1.UsageRecord {
	if r == nil {
		return nil
	}
	return &usagev1.UsageRecord{
		Id:           r.ID,
		TenantId:     r.TenantID,
		SubjectId:    r.SubjectID,
		AgentId:      r.AgentID,
		TaskId:       r.TaskID,
		RefKind:      r.RefKind,
		RefId:        r.RefID,
		Provider:     r.Provider,
		Model:        r.Model,
		Kind:         r.Kind,
		InputTokens:  r.InputTokens,
		OutputTokens: r.OutputTokens,
		TotalTokens:  r.TotalTokens,
		CostMicros:   r.CostMicros,
		Currency:     r.Currency,
		PriceVersion: r.PriceVersion,
		CreatedAt:    formatTime(r.CreatedAt),
	}
}
