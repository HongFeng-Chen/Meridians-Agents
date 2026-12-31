package service

// 审计日志查询面：实现 api/audit/v1 的 AuditService。
// 数据由 internal/biz/audit 异步落库；查询是全平台视角，按 audit:read 权限放行。

import (
	"context"
	"strconv"
	"strings"
	"time"

	auditv1 "go_agent/api/audit/v1"
	"go_agent/internal/biz/audit"
	"go_agent/internal/pkg/authz"
)

// AuditService 审计事件查询服务。
type AuditService struct {
	auditv1.UnimplementedAuditServiceServer

	uc *audit.UseCase
}

var (
	_ auditv1.AuditServiceHTTPServer = (*AuditService)(nil)
	_ auditv1.AuditServiceServer     = (*AuditService)(nil)
)

// NewAuditService 创建审计查询服务
func NewAuditService(uc *audit.UseCase) *AuditService {
	return &AuditService{uc: uc}
}

// ListAudits 审计事件查询：按动作 / 结果 / 资源 / 用户 / 时间范围过滤。
func (s *AuditService) ListAudits(ctx context.Context, req *auditv1.ListAuditsRequest) (*auditv1.ListAuditsReply, error) {
	if err := requirePerm(ctx, authz.PermAuditRead, "audit.list", "audit", ""); err != nil {
		return nil, err
	}
	f := audit.Filter{
		Action:   strings.TrimSpace(req.GetAction()),
		Result:   strings.TrimSpace(req.GetResult()),
		Resource: strings.TrimSpace(req.GetResource()),
		UserID:   strings.TrimSpace(req.GetUser()),
		Since:    parseAuditTime(req.GetSince()),
		Until:    parseAuditTime(req.GetUntil()),
	}
	if n, err := strconv.Atoi(strings.TrimSpace(req.GetLimit())); err == nil {
		f.Limit = n
	}
	list, err := s.uc.List(ctx, f)
	if err != nil {
		return nil, internalErr(err)
	}
	out := &auditv1.ListAuditsReply{
		Events: make([]*auditv1.AuditEvent, 0, len(list)),
		Total:  int32(len(list)),
	}
	for i := range list {
		out.Events = append(out.Events, toAuditEvent(&list[i]))
	}
	return out, nil
}

// parseAuditTime 支持 RFC3339 与相对时间（如 24h、7d）；无法解析按未指定处理。
func parseAuditTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d)
	}
	// 7d 这类写法 time.ParseDuration 不支持
	if n, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && strings.HasSuffix(s, "d") {
		return time.Now().AddDate(0, 0, -n)
	}
	return time.Time{}
}
