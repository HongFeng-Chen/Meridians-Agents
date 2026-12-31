package service

// 执行链路运维领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运，查询过滤与租户校验留在 ops_service.go / internal/biz/agentfactory。

import (
	"time"

	opsv1 "go_agent/api/ops/v1"
	"go_agent/internal/biz/agentfactory"
)

func toWorker(w *agentfactory.Worker) *opsv1.Worker {
	if w == nil {
		return nil
	}
	return &opsv1.Worker{
		Key:         w.Key,
		Host:        w.Host,
		Capacity:    int32(w.Capacity),
		Running:     int32(w.Running),
		Status:      w.Status,
		StartedAt:   formatTime(w.StartedAt),
		HeartbeatAt: formatTime(w.HeartbeatAt),
		ExpiresAt:   formatTime(w.ExpiresAt),
		Alive:       w.Alive,
	}
}

func toLeaseView(t *agentfactory.Task) *opsv1.LeaseView {
	if t == nil {
		return nil
	}
	return &opsv1.LeaseView{
		TaskId:         t.ID,
		AgentKey:       t.AgentKey,
		Title:          t.Title,
		Attempt:        int32(t.Attempt),
		LeaseOwner:     t.LeaseOwner,
		LeaseExpiresAt: optionalTime(t.LeaseExpiresAt),
		DeadlineAt:     optionalTime(t.DeadlineAt),
		StartedAt:      optionalTime(t.StartedAt),
		TenantId:       t.TenantID,
	}
}

func toOpsTask(t *agentfactory.Task) *opsv1.Task {
	if t == nil {
		return nil
	}
	return &opsv1.Task{
		Id:               t.ID,
		AgentDefId:       t.AgentDefID,
		AgentKey:         t.AgentKey,
		Title:            t.Title,
		Input:            t.Input,
		Status:           t.Status,
		Progress:         int32(t.Progress),
		Result:           t.Result,
		ErrorMsg:         t.ErrorMsg,
		ParentTaskId:     t.ParentTaskID,
		Depth:            int32(t.Depth),
		ConvId:           t.ConvID,
		UserId:           t.UserID,
		TenantId:         t.TenantID,
		SnapshotId:       t.SnapshotID,
		DelegatedCaps:    t.DelegatedCaps,
		Attempt:          int32(t.Attempt),
		MaxAttempts:      int32(t.MaxAttempts),
		LeaseOwner:       t.LeaseOwner,
		LeaseExpiresAt:   formatTime(t.LeaseExpiresAt),
		DeadlineAt:       formatTime(t.DeadlineAt),
		NextAttemptAt:    formatTime(t.NextAttemptAt),
		DeadLetterReason: t.DeadLetterReason,
		TraceId:          t.TraceID,
		CreatedAt:        formatTime(t.CreatedAt),
		StartedAt:        formatTime(t.StartedAt),
		FinishedAt:       formatTime(t.FinishedAt),
		Archived:         t.Archived,
	}
}

func toSnapshot(s *agentfactory.Snapshot) *opsv1.AgentSnapshot {
	if s == nil {
		return nil
	}
	return &opsv1.AgentSnapshot{
		Id:         s.ID,
		AgentDefId: s.AgentDefID,
		AgentKey:   s.AgentKey,
		Version:    int32(s.Version),
		Checksum:   s.Checksum,
		Config:     s.Config,
		Deps:       s.Deps,
		CreatedAt:  formatTime(s.CreatedAt),
	}
}

// optionalTime 零值时间返回 nil（JSON 省略该字段），否则格式化为 RFC3339。
func optionalTime(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := formatTime(t)
	return &s
}
