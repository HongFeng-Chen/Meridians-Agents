package server

// 链路追踪接口的接线用例（/api/v2/traces* 已迁入 trace.v1 生成路由）。
//
// 重点验证：生成路由的 query 绑定、dev 态运维准入、以及 Span.Attrs
// 经 Struct 编码后仍是前端期望的扁平 JSON（布尔保持布尔、数字保持数字）。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	tracev1 "go_agent/api/trace/v1"
	"go_agent/internal/pkg/trace"
	"go_agent/internal/service"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
)

func newTraceTestServer(t *testing.T) (*httptest.Server, *trace.Store) {
	t.Helper()
	h, err := trace.Init(trace.Config{MaxTraces: 8})
	if err != nil {
		t.Fatalf("初始化 trace 失败: %v", err)
	}
	t.Cleanup(func() { _ = h.Shutdown(t.Context()) })

	start := time.Date(2026, 12, 31, 0, 0, 0, 123456789, time.UTC)
	h.Store.Add(trace.Span{
		TraceID:    "trace-1",
		SpanID:     "span-1",
		Name:       "task.run",
		Kind:       trace.KindTask,
		Start:      start,
		End:        start.Add(12 * time.Millisecond),
		DurationMS: 12,
		Status:     "ok",
		Attrs: map[string]any{
			"mcp.replayed":      true,
			"llm.model":         "qwen-max",
			"llm.prompt_tokens": int64(12),
			"task.agent_key":    "agent-a",
		},
	})

	srv := khttp.NewServer(khttp.Middleware(newGate(nil).middleware()))
	tracev1.RegisterTraceServiceHTTPServer(srv, service.NewTraceService(nil))
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, h.Store
}

func TestTracesRoute(t *testing.T) {
	ts, _ := newTraceTestServer(t)

	resp, err := http.Get(ts.URL + "/api/v2/traces?limit=5")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", resp.StatusCode, body)
	}
	var out struct {
		Enabled bool `json:"enabled"`
		Total   int  `json:"total"`
		Traces  []struct {
			TraceID string `json:"trace_id"`
			Agent   string `json:"agent_key"`
			Spans   []struct {
				SpanID     string         `json:"span_id"`
				Status     string         `json:"status"`
				DurationMS int64          `json:"duration_ms"`
				Attrs      map[string]any `json:"attrs"`
				ParentID   string         `json:"parent_id"`
			} `json:"spans"`
		} `json:"traces"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("响应解析失败: %v（%s）", err, body)
	}
	if !out.Enabled || out.Total != 1 || len(out.Traces) != 1 {
		t.Fatalf("列表响应异常: %s", body)
	}
	tr := out.Traces[0]
	if tr.TraceID != "trace-1" || tr.Agent != "agent-a" || len(tr.Spans) != 1 {
		t.Fatalf("trace 字段异常: %s", body)
	}
	sp := tr.Spans[0]
	if sp.DurationMS != 12 || sp.Status != "ok" {
		t.Fatalf("span 字段异常: %s", body)
	}
	// attrs 必须是扁平 JSON 对象：布尔仍是布尔（前端用 === true 判断幂等回放）
	if v, ok := sp.Attrs["mcp.replayed"].(bool); !ok || !v {
		t.Fatalf("attrs[mcp.replayed] 应为 true，实际 %#v", sp.Attrs["mcp.replayed"])
	}
	if v, ok := sp.Attrs["llm.prompt_tokens"].(float64); !ok || v != 12 {
		t.Fatalf("attrs[llm.prompt_tokens] 应为数字 12，实际 %#v", sp.Attrs["llm.prompt_tokens"])
	}
	if sp.Attrs["llm.model"] != "qwen-max" {
		t.Fatalf("attrs[llm.model] 异常: %#v", sp.Attrs["llm.model"])
	}
}

func TestTraceDetailRoute(t *testing.T) {
	ts, _ := newTraceTestServer(t)

	resp, err := http.Get(ts.URL + "/api/v2/traces/detail?trace_id=trace-1")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", resp.StatusCode, body)
	}
	var got struct {
		TraceID string `json:"trace_id"`
		Spans   []any  `json:"spans"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("响应解析失败: %v（%s）", err, body)
	}
	if got.TraceID != "trace-1" || len(got.Spans) != 1 {
		t.Fatalf("详情响应异常: %s", body)
	}

	// 不存在的 trace → 404；非法 task_id → 400（均在进入任务查询前被拦截）
	resp2, err := http.Get(ts.URL + "/api/v2/traces/detail?trace_id=missing")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("未知 trace 期望 404，实际 %d", resp2.StatusCode)
	}
	resp3, err := http.Get(ts.URL + "/api/v2/traces?task_id=abc")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 task_id 期望 400，实际 %d", resp3.StatusCode)
	}
}
