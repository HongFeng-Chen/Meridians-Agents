package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// InputSchema 工具的入参 JSON Schema：参数按位置平铺，请求体放 body 字段
// （body 不摊平：避免和路径/查询参数重名，模型也更容易区分「放哪」）。
func (o ProxyOp) InputSchema() string {
	props := map[string]any{}
	var required []any
	for _, p := range o.Params {
		prop := map[string]any{"type": defaultStr(p.Type, "string")}
		if p.Format != "" {
			prop["format"] = p.Format
		}
		if p.Description != "" {
			prop["description"] = p.Description
		}
		if p.Default != nil {
			prop["default"] = p.Default
		}
		if len(p.Enum) > 0 {
			prop["enum"] = p.Enum
		}
		switch p.In {
		case "path":
			prop["description"] = joinDesc(p.Description, "（路径参数）")
		case "query":
			prop["description"] = joinDesc(p.Description, "（查询参数）")
		case "header":
			prop["description"] = joinDesc(p.Description, "（请求头）")
		}
		props[p.Name] = prop
		if p.Required {
			required = append(required, p.Name)
		}
	}
	if o.BodySchema != "" {
		var body map[string]any
		if err := json.Unmarshal([]byte(o.BodySchema), &body); err == nil {
			body["description"] = joinDesc(str(body["description"]), "（请求体，JSON）")
			props["body"] = body
			if req, ok := body["required"].([]any); ok && len(req) > 0 {
				// body 必填由 schema 内部的 required 表达，外层不再重复
				_ = req
			}
		}
	}
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	b, _ := json.Marshal(schema)
	return string(b)
}

// Route 工具到 HTTP 请求的映射（落 tools.route）。
type proxyRoute struct {
	Method   string       `json:"method"`
	Path     string       `json:"path"`
	Params   []ProxyParam `json:"params,omitempty"`
	BodyType string       `json:"body_type,omitempty"`
}

// RouteJSON 序列化路由映射。
func (o ProxyOp) RouteJSON(bodyType string) string {
	r := proxyRoute{Method: o.Method, Path: o.Path, BodyType: bodyType, Params: o.Params}
	b, _ := json.Marshal(r)
	return string(b)
}

func decodeProxyRoute(raw string) (*proxyRoute, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("%w: 工具缺少 route 映射（请重新同步该代理）", ErrToolDisabled)
	}
	var r proxyRoute
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, fmt.Errorf("route 映射解析失败: %w", err)
	}
	if r.Method == "" || r.Path == "" {
		return nil, fmt.Errorf("route 映射不完整（缺 method 或 path）")
	}
	return &r, nil
}

// opToolName 工具名：优先 operationId，缺失时用 method + path 生成。
// 归一化成 [a-z0-9_]：LLM 调用与能力名前缀（mcp:ns__tool）都要求可解析。
func opToolName(operationID, method, path string) string {
	if s := sanitizeToolName(operationID); s != "" {
		return s
	}
	segs := []string{method}
	for _, seg := range strings.Split(strings.Trim(path, "/"), "/") {
		if seg == "" {
			continue
		}
		seg = strings.Trim(seg, "{}")
		if seg == "" {
			continue
		}
		segs = append(segs, seg)
	}
	return sanitizeToolName(strings.Join(segs, "_"))
}

func sanitizeToolName(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	lastUnderscore := func() bool {
		bs := b.String()
		return len(bs) > 0 && bs[len(bs)-1] == '_'
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			// 驼峰转下划线：getUser → get_user
			if b.Len() > 0 && !lastUnderscore() {
				prev := b.String()[b.Len()-1]
				if prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9' {
					b.WriteByte('_')
				}
			}
			b.WriteRune(r + 32)
		default:
			if b.Len() > 0 && !lastUnderscore() {
				b.WriteByte('_')
			}
		}
	}
	out := strings.Trim(b.String(), "_")
	if len(out) > 96 {
		out = out[:96]
	}
	if out == "" {
		return ""
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "op_" + out
	}
	return out
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case bool:
		return strconv.FormatBool(t)
	default:
		return fmt.Sprint(t)
	}
}

func defaultStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

func joinDesc(desc, extra string) string {
	desc = strings.TrimSpace(desc)
	if desc == "" {
		return strings.TrimPrefix(extra, "（")
	}
	return desc + " " + extra
}

// pickJSONContent 从 requestBody.content 里挑 JSON（或第一个）媒体类型的 schema。
func pickJSONContent(content map[string]any) map[string]any {
	for _, k := range []string{"application/json", "application/*+json"} {
		if m := asMap(content[k]); m != nil {
			if s := asMap(m["schema"]); s != nil {
				return s
			}
		}
	}
	keys := make([]string, 0, len(content))
	for k := range content {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if m := asMap(content[k]); m != nil {
			if s := asMap(m["schema"]); s != nil {
				return s
			}
		}
	}
	return nil
}

// loadSpec 读取文档内容：粘贴内容优先，否则带鉴权头抓取 URL。
func (e *proxyEngine) loadSpec(ctx context.Context, s Server, cfg *ProxySpec) (*specDoc, error) {
	text := strings.TrimSpace(cfg.SpecText)
	if text == "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.SpecURL, nil)
		if err != nil {
			return nil, fmt.Errorf("文档地址不合法: %w", err)
		}
		req.Header.Set("Accept", "application/json, application/yaml, text/yaml, */*")
		if err := e.applyAuth(ctx, s, cfg, req); err != nil {
			return nil, err
		}
		resp, err := e.client(cfg).Do(req)
		if err != nil {
			return nil, fmt.Errorf("获取文档失败: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("获取文档失败：HTTP %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxSpecBytes+1))
		if err != nil {
			return nil, fmt.Errorf("读取文档失败: %w", err)
		}
		if len(body) > maxSpecBytes {
			return nil, fmt.Errorf("文档超过 %d MB 上限", maxSpecBytes>>20)
		}
		text = string(body)
	}
	d, err := parseSpecText([]byte(text))
	if err != nil {
		return nil, err
	}
	if cfg.BaseURL != "" {
		d.baseURL = strings.TrimRight(cfg.BaseURL, "/")
	}
	if d.baseURL == "" {
		return nil, fmt.Errorf("文档没有声明服务地址，请填写 base_url")
	}
	return d, nil
}
