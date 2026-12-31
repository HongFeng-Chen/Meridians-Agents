package service

// 审计记录 ↔ 协议消息转换。

import (
	auditv1 "go_agent/api/audit/v1"
	"go_agent/internal/biz/audit"
)

func toAuditEvent(r *audit.Record) *auditv1.AuditEvent {
	return &auditv1.AuditEvent{
		Id:         r.ID,
		Ts:         formatTime(r.Ts),
		Action:     r.Action,
		Result:     r.Result,
		Resource:   r.Resource,
		ResourceId: r.ResourceID,
		Risk:       r.Risk,
		UserId:     r.UserID,
		TenantId:   r.TenantID,
		AuthType:   r.AuthType,
		Admin:      r.Admin,
		Local:      r.Local,
		Ip:         r.IP,
		Detail:     r.Detail,
		TraceId:    r.TraceID,
		LatencyMs:  r.LatencyMS,
	}
}
