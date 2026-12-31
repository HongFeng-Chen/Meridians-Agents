package llm

import (
	"context"
	"go_agent/internal/pkg/identity"
	"go_agent/internal/pkg/metrics"
	"time"
	"unicode/utf8"

	"github.com/go-kratos/kratos/v3/log"
)

// record 异步落一条调用历史：写失败只告警，绝不拖慢/阻断 LLM 调用本身。
// 输入/输出内容截断落库（详情弹层展示用），字符数记截断前的全量。
func (m *Manager) record(ctx context.Context, provider, model, scene string, temp float64, system, user, out string, usage Usage, cost time.Duration, err error) {
	// 指标先行：即使 calls 仓库没配置（单测/最小部署），用量与成本也要可观测
	m.observe(provider, model, scene, usage, err)
	// 账单：与调用历史独立的一路（历史可清，账单要长期可查）
	m.charge(ctx, provider, model, usage, err)

	if m.calls == nil {
		return
	}
	meta := MetaFrom(ctx)
	fullPrompt := PromptFull(system, user)
	// 归属随写入定型：prompt/reply 原文属于用户数据，事后无法可靠反推
	info := identity.From(ctx)
	rec := CallRecord{
		TenantID:    info.TenantID,
		UserID:      info.UserID,
		Provider:    provider,
		Model:       model,
		Scene:       sceneOr(scene),
		Purpose:     meta.Purpose,
		TaskID:      meta.TaskID,
		AgentKey:    meta.AgentKey,
		Temperature: temp,
		DurationMS:  cost.Milliseconds(),
		OK:          err == nil,
		// 字符数按 rune 计（中文 1 字 = 1 字符），与详情弹层「原文 X 字符」口径一致
		PromptChars: utf8.RuneCountInString(fullPrompt),
		ReplyChars:  utf8.RuneCountInString(out),
		PromptText:  truncateText(fullPrompt, maxPromptText),
		ReplyText:   truncateText(out, maxReplyText),
		Usage:       usage,
	}
	if err != nil {
		msg := err.Error()
		if len(msg) > 300 {
			msg = msg[:300]
		}
		rec.ErrorMsg = msg
	}
	go func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if e := m.calls.Insert(c, rec); e != nil {
			log.Warn("[llm] 调用历史写入失败", "err", e)
		}
	}()
}

// charge 成本记账（异步、失败只告警）：
// 记账失败绝不能让一次已经付费成功的 LLM 调用变成业务失败。
func (m *Manager) charge(ctx context.Context, provider, model string, usage Usage, err error) {
	if m.cost == nil {
		return
	}
	total := usage.TotalTokens
	if total == 0 {
		total = usage.PromptTokens + usage.CompletionTokens
	}
	// 没有用量也不产生成本 → 没有记账价值（例如连不上模型）
	if total == 0 {
		return
	}
	meta := MetaFrom(ctx)
	info := identity.From(ctx)
	ev := CostEvent{
		TenantID:         info.TenantID,
		UserID:           info.UserID,
		AgentKey:         meta.AgentKey,
		TaskID:           meta.TaskID,
		RefKind:          meta.RefKind,
		RefID:            meta.RefID,
		Provider:         provider,
		Model:            model,
		Purpose:          meta.Purpose,
		OK:               err == nil,
		PromptTokens:     int64(usage.PromptTokens),
		CompletionTokens: int64(usage.CompletionTokens),
		TotalTokens:      int64(total),
		CostMicros:       CostMicros(int64(usage.PromptTokens), int64(usage.CompletionTokens), m.priceIn, m.priceOut),
		Currency:         "CNY",
		PriceVersion:     PriceVersion(m.priceIn, m.priceOut),
	}
	go func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if e := m.cost.RecordCost(c, ev); e != nil {
			log.Warn("[llm] 成本记账失败", "model", model, "task", ev.TaskID, "err", e)
		}
	}()
}

// ListCalls 调用历史（时间倒序 + 总数）
func (m *Manager) ListCalls(ctx context.Context, f CallFilter) ([]CallRecord, int64, error) {
	if m.calls == nil {
		return nil, 0, nil
	}
	return m.calls.List(ctx, f)
}

// CallStats 调用历史统计（含按模型聚合）
func (m *Manager) CallStats(ctx context.Context, tenantID, userID string) (CallStats, error) {
	if m.calls == nil {
		return CallStats{}, nil
	}
	return m.calls.Stats(ctx, tenantID, userID)
}

// UsageBreakdown token 用量下钻（按 agent/scene/purpose/model 维度排行）
func (m *Manager) UsageBreakdown(ctx context.Context, dim string, days int) ([]UsageRow, error) {
	if m.calls == nil {
		return nil, nil
	}
	return m.calls.Breakdown(ctx, dim, days)
}

// observe 上报 LLM 用量与成本指标（Prometheus 文本端点直接可查）：
//
//	llm_calls_total{provider,model,ok}
//	llm_tokens_total{model,kind}
//	llm_cost_cny_total{model}          —— 按配置单价估算
//	llm_call_errors_total{provider}
func (m *Manager) observe(provider, model, scene string, usage Usage, err error) {
	ok := "true"
	if err != nil {
		ok = "false"
		metrics.Default.Inc("llm_call_errors_total", metrics.Labels{"provider": provider, "model": model})
	}
	metrics.Default.Inc("llm_calls_total", metrics.Labels{"provider": provider, "model": model, "ok": ok, "scene": sceneOr(scene)})
	if usage.TotalTokens > 0 {
		metrics.Default.Add("llm_tokens_total", metrics.Labels{"model": model, "kind": "prompt"}, float64(usage.PromptTokens))
		metrics.Default.Add("llm_tokens_total", metrics.Labels{"model": model, "kind": "completion"}, float64(usage.CompletionTokens))
	}
	if m.priceIn > 0 || m.priceOut > 0 {
		cny := float64(usage.PromptTokens)/1e6*m.priceIn + float64(usage.CompletionTokens)/1e6*m.priceOut
		if cny > 0 {
			metrics.Default.Add("llm_cost_cny_total", metrics.Labels{"model": model}, cny)
		}
	}
}
