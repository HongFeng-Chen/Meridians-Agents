package service

// 成本中心域（V2）：用量记录与聚合查询。
//
// 本文件是 api/usage/v1/usage.proto 的服务端实现：租户与记账主体永远由
// principal.From(ctx) 决定，不接受请求体里自报的跨租户身份；聚合规则在 internal/biz/usage。

import (
	"context"
	"strings"
	"time"

	usagev1 "go_agent/api/usage/v1"
	"go_agent/internal/biz/usage"
	"go_agent/internal/pkg/principal"
)

// UsageService 成本中心。
type UsageService struct {
	usagev1.UnimplementedUsageServiceServer

	uc *usage.UseCase
}

var (
	_ usagev1.UsageServiceHTTPServer = (*UsageService)(nil)
	_ usagev1.UsageServiceServer     = (*UsageService)(nil)
)

// NewUsageService 创建成本中心服务
func NewUsageService(uc *usage.UseCase) *UsageService {
	return &UsageService{uc: uc}
}

// RecordUsage 记录一次用量。
func (s *UsageService) RecordUsage(ctx context.Context, req *usagev1.UsageRecord) (*usagev1.UsageRecord, error) {
	in := &usage.Record{
		ID:           req.GetId(),
		TenantID:     req.GetTenantId(),
		SubjectID:    req.GetSubjectId(),
		AgentID:      req.GetAgentId(),
		TaskID:       req.GetTaskId(),
		RefKind:      req.GetRefKind(),
		RefID:        req.GetRefId(),
		Provider:     req.GetProvider(),
		Model:        req.GetModel(),
		Kind:         req.GetKind(),
		InputTokens:  req.GetInputTokens(),
		OutputTokens: req.GetOutputTokens(),
		TotalTokens:  req.GetTotalTokens(),
		CostMicros:   req.GetCostMicros(),
		Currency:     req.GetCurrency(),
		PriceVersion: req.GetPriceVersion(),
	}
	if raw := strings.TrimSpace(req.GetCreatedAt()); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, badRequest("created_at 需为 RFC3339 时间")
		}
		in.CreatedAt = t
	}
	rec, err := s.uc.Record(ctx, principal.From(ctx), in)
	if err != nil {
		return nil, mapUsageErr(err)
	}
	return toUsageRecord(rec), nil
}

// SummaryUsage 用量聚合查询。
func (s *UsageService) SummaryUsage(ctx context.Context, req *usagev1.UsageSummaryRequest) (*usagev1.UsageSummaryReply, error) {
	f := usage.Filter{
		AgentID:   strings.TrimSpace(req.GetAgentId()),
		SubjectID: strings.TrimSpace(req.GetSubjectId()),
		TaskID:    strings.TrimSpace(req.GetTaskId()),
		RefKind:   strings.TrimSpace(req.GetRefKind()),
		RefID:     strings.TrimSpace(req.GetRefId()),
		GroupBy:   strings.TrimSpace(req.GetGroupBy()),
	}
	// kind 只在显式指定时过滤：KindOf("") 会归一化成 llm，
	// 直接赋值等于把 embedding / mcp 等非 llm 成本永久排除在汇总之外
	if k := strings.TrimSpace(req.GetKind()); k != "" {
		f.Kind = usage.KindOf(k)
	}
	var err error
	if f.Since, err = parseRFC3339Param(req.GetSince()); err != nil {
		return nil, badRequest("since 需为 RFC3339 时间")
	}
	if f.Until, err = parseRFC3339Param(req.GetUntil()); err != nil {
		return nil, badRequest("until 需为 RFC3339 时间")
	}
	list, err := s.uc.Summary(ctx, principal.From(ctx), f)
	if err != nil {
		return nil, mapUsageErr(err)
	}
	out := &usagev1.UsageSummaryReply{Buckets: make([]*usagev1.UsageBucket, 0, len(list)), Total: int32(len(list))}
	for i := range list {
		out.Buckets = append(out.Buckets, &usagev1.UsageBucket{
			Key:          list[i].Key,
			InputTokens:  list[i].InputTokens,
			OutputTokens: list[i].OutputTokens,
			TotalTokens:  list[i].TotalTokens,
			CostMicros:   list[i].CostMicros,
			Calls:        list[i].Calls,
		})
	}
	return out, nil
}

// parseRFC3339Param 解析可选时间参数；空串表示不限制。
func parseRFC3339Param(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339, raw)
}
