package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"go_agent/internal/biz/history"
	"go_agent/internal/pkg/principal"
	"go_agent/internal/pkg/trace"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// CallTool 调用工具：toolID 与 uniqueName 二选一。
// 每次调用异步落一条 MCP 调用历史（op_histories），任务内调用经 WithTask 自动关联 task。
//
// 幂等（见 idem.go）：context 带 WithIdemKey 时，先查 mcp_call_records，
// 命中成功记录直接回放（Replayed=true）；执行成功后写记录——这是任务
// 重试链路防重复副作用的最后防线。失败与 IsError 结果不缓存。
func (u *UseCase) CallTool(ctx context.Context, toolID uint64, uniqueName string, args map[string]any) (res *CallResult, err error) {
	start := time.Now()
	// 工具调用 span：挂在任务链路的 task.run 下面。埋点放在最外层而不是
	// callToolRaw 里，是因为「查库 / 幂等回放 / 代理转发」整段都属于这次调用，
	// 只统计真正发 HTTP 的那截会漏掉最慢的幂等查询。
	ctx, span := trace.Start(ctx, "mcp.call", trace.String(trace.AttrKind, trace.KindTool))
	defer func() { span.End(err) }()

	refName := uniqueName
	replayed := false
	defer func() {
		u.recordCallHistory(ctx, start, refName, args, res, replayed, err)
	}()

	t, err := u.resolveTool(ctx, toolID, uniqueName)
	if err != nil {
		return nil, err
	}
	refName = t.UniqueName
	span.Set(trace.AttrToolName, t.UniqueName)
	if !t.Enabled {
		return nil, fmt.Errorf("%w: %s", ErrToolDisabled, t.UniqueName)
	}
	s, err := u.repo.GetServer(ctx, t.ServerID)
	if err != nil {
		return nil, err
	}
	if !s.Enabled {
		return nil, fmt.Errorf("%w: %s", ErrServerDisabled, s.Name)
	}
	// 执行前判权：所有调用路径（聊天 / Agent 任务 / 管理面）最终都汇聚到这里，
	// 单点收口避免遗漏。未登记的服务由 CanUse 兼容放行。
	if err := u.checkAccess(ctx, s); err != nil {
		return nil, err
	}

	// 幂等回放：命中成功记录直接返回，不再调用工具。
	// 只有工具开启了「幂等设置」才参与去重：未开启的工具每次调用都照常执行
	// （不查记录、不落记录），对应「如果任务重试不需要保证幂等则继续执行」。
	idemKey := IdemKeyFrom(ctx)
	if !t.Idempotent {
		idemKey = ""
	}
	if out := u.replayCall(ctx, span, idemKey, start); out != nil {
		replayed = true
		return out, nil
	}

	res, err = u.callToolRaw(ctx, *s, t, args)
	if err != nil {
		return nil, err
	}
	// 成功才落幂等记录（IsError 同样不缓存：工具端报错时副作用状态未知，
	// 缓存错误回放会让重试永远停在同一个错上）
	if idemKey != "" && !res.IsError {
		u.saveCallRecord(ctx, idemKey, *t, args, res)
	}
	return res, nil
}

// resolveTool 按 id 或唯一名查工具（二选一，id 优先）。
func (u *UseCase) resolveTool(ctx context.Context, toolID uint64, uniqueName string) (*Tool, error) {
	if toolID > 0 {
		return u.repo.GetTool(ctx, toolID)
	}
	return u.repo.GetToolByUniqueName(ctx, uniqueName)
}

// checkAccess 服务级调用判权：未登记的服务由 CanUse 兼容放行。
func (u *UseCase) checkAccess(ctx context.Context, s *Server) error {
	if u.access == nil {
		return nil
	}
	ok, err := u.access.CanUse(ctx, principal.From(ctx), s.Name)
	if err != nil {
		return fmt.Errorf("MCP 访问判定失败: %w", err)
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrAccessDenied, s.Name)
	}
	return nil
}

// replayCall 幂等回放：命中成功记录直接返回，不再调用工具（返回 nil 表示未命中）。
// 幂等存储故障不能阻断调用：降级为不去重（有副作用重复的风险，
// 但比「存储一挂所有任务工具调用全失败」好得多）。
func (u *UseCase) replayCall(ctx context.Context, span *trace.SpanHandle, idemKey string, start time.Time) *CallResult {
	if idemKey == "" {
		return nil
	}
	hit, err := u.repo.GetCallRecord(ctx, idemKey)
	if err != nil {
		log.Warn("幂等记录查询失败，降级为不去重", "key", idemKey, "err", err)
		return nil
	}
	if hit == nil || !hit.OK || hit.Result == nil {
		return nil
	}
	span.Set(trace.AttrToolReplayed, true)
	out := *hit.Result
	out.Replayed = true
	out.ElapsedMs = time.Since(start).Milliseconds()
	return &out
}

// saveCallRecord 落幂等记录；写失败不阻断本次调用（最多损失一次重试保护）。
func (u *UseCase) saveCallRecord(ctx context.Context, idemKey string, t Tool, args map[string]any, res *CallResult) {
	if err := u.repo.SaveCallRecord(ctx, &IdemRecord{
		IdemKey:  idemKey,
		TaskID:   taskIDFromIdemKey(idemKey),
		Tool:     t.UniqueName,
		ArgsHash: ArgsHash(args),
		OK:       true,
		Result:   res,
	}); err != nil {
		log.Warn("幂等记录写入失败", "key", idemKey, "err", err)
	}
}

// recordCallHistory 异步语义的调用历史（op_histories）：参数摘要、结果摘要与耗时。
func (u *UseCase) recordCallHistory(ctx context.Context, start time.Time, refName string, args map[string]any, res *CallResult, replayed bool, err error) {
	if u.hist == nil {
		return
	}
	rec := &history.Record{
		Kind:      history.KindMCPCall,
		Ref:       refName,
		OK:        err == nil,
		LatencyMS: time.Since(start).Milliseconds(),
	}
	if argsJSON, e := json.Marshal(args); e == nil {
		rec.Query = string(argsJSON)
	}
	if err != nil {
		rec.Summary = err.Error()
	} else if res != nil {
		rec.Summary = callResultSummary(res)
		if replayed {
			rec.Summary = "[幂等回放] " + rec.Summary
		}
	}
	u.hist.Record(ctx, rec)
}

// callToolRaw 按服务传输方式真正调用（proxy 映射 or 原生 MCP 协议）
func (u *UseCase) callToolRaw(ctx context.Context, s Server, t *Tool, args map[string]any) (*CallResult, error) {
	// 代理：按 route 映射拼 HTTP 请求并注入鉴权
	if s.Transport == TransportProxy {
		r, cerr := u.proxy.Call(ctx, s, *t, args)
		if cerr != nil {
			u.markError(ctx, s, cerr)
			return nil, fmt.Errorf("调用接口 %s 失败: %w", t.UniqueName, cerr)
		}
		u.markSuccess(ctx, s)
		return r, nil
	}
	cli, err := u.mgr.Ensure(ctx, s, u.options(s.ID))
	if err != nil {
		u.markError(ctx, s, err)
		return nil, fmt.Errorf("连接 MCP 服务 %s 失败: %w", s.Name, err)
	}
	r, err := cli.CallTool(ctx, t.ToolName, args)
	if err != nil {
		u.markError(ctx, s, err)
		return nil, fmt.Errorf("调用工具 %s 失败: %w", t.UniqueName, err)
	}
	u.markSuccess(ctx, s)
	return &r, nil
}

// markSuccess 调用成功后刷新服务状态（运行中、最近活跃时间、清除错误）。
func (u *UseCase) markSuccess(ctx context.Context, s Server) {
	u.saveStatus(ctx, s, func(st *Status) {
		st.Running = true
		st.LastPingAt = time.Now()
		st.ErrorMsg = ""
	})
}

// taskIDFromIdemKey 从幂等键里取回任务 ID（观测列用；解析失败返回 0，不影响主流程）
func taskIDFromIdemKey(key string) uint64 {
	// task:<id>:turn:<n>:<tool>:<hash>
	var id uint64
	if _, err := fmt.Sscanf(key, "task:%d:", &id); err != nil {
		return 0
	}
	return id
}

// callResultSummary 调用结果摘要（文本内容拼接，截断到 500 字符内）
func callResultSummary(r *CallResult) string {
	var b strings.Builder
	if r.Structured != "" {
		b.WriteString(r.Structured)
	}
	for _, p := range r.Content {
		if b.Len() > 0 {
			b.WriteString(" | ")
		}
		if p.Text != "" {
			b.WriteString(p.Text)
		} else if p.Data != "" {
			b.WriteString(fmt.Sprintf("[%s %d 字]", p.Type, len(p.Data)))
		}
	}
	out := strings.TrimSpace(b.String())
	if r.IsError {
		out = "[isError] " + out
	}
	rs := []rune(out)
	if len(rs) > 500 {
		out = string(rs[:500])
	}
	return out
}
