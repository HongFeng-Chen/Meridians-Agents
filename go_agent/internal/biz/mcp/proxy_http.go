package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// do 发请求并读响应体（限流读取）。
func (e *proxyEngine) do(req *http.Request, cfg *ProxySpec) (*http.Response, []byte, error) {
	if req.Body != nil && req.GetBody == nil {
		// 保留重放能力（401 重试要用）
		buf, _ := io.ReadAll(io.LimitReader(req.Body, 10<<20))
		req.Body = io.NopCloser(bytes.NewReader(buf))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buf)), nil }
	}
	resp, err := e.client(cfg).Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("请求 %s %s 失败: %w", req.Method, req.URL.Host, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyRespBytes))
	if err != nil {
		return resp, nil, fmt.Errorf("读取响应失败: %w", err)
	}
	if len(body) >= maxProxyRespBytes {
		body = append(body, []byte("\n…（响应超过 256KB 已截断）")...)
	}
	return resp, body, nil
}

func attachBody(req *http.Request, payload any, bodyType string) error {
	if bodyType == "form" {
		m, ok := payload.(map[string]any)
		if !ok {
			return fmt.Errorf("form 请求体必须是对象")
		}
		form := url.Values{}
		for k, v := range m {
			form.Set(k, queryString(v))
		}
		encoded := form.Encode()
		req.Body = io.NopCloser(strings.NewReader(encoded))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(encoded)), nil }
		req.ContentLength = int64(len(encoded))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return nil
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("请求体序列化失败: %w", err)
	}
	req.Body = io.NopCloser(bytes.NewReader(b))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
	// 显式声明长度：否则部分服务端（含 Python BaseHTTPRequestHandler）读不到 body
	req.ContentLength = int64(len(b))
	req.Header.Set("Content-Type", "application/json")
	return nil
}

// replacePathParam 替换 {name} 与 {name:regex} 两种占位。
func replacePathParam(path, name, value string) string {
	path = strings.ReplaceAll(path, "{"+name+"}", url.PathEscape(value))
	// Swagger2 支持带正则的占位：{id:\\d+}
	for {
		i := strings.Index(path, "{"+name+":")
		if i < 0 {
			break
		}
		j := strings.Index(path[i:], "}")
		if j < 0 {
			break
		}
		path = path[:i] + url.PathEscape(value) + path[i+j+1:]
	}
	return path
}

// missingPathParams 找出未替换的占位符。
func missingPathParams(path string) []string {
	var out []string
	for {
		i := strings.Index(path, "{")
		if i < 0 {
			break
		}
		j := strings.Index(path[i:], "}")
		if j < 0 {
			break
		}
		seg := path[i+1 : i+j]
		if k := strings.Index(seg, ":"); k >= 0 {
			seg = seg[:k]
		}
		out = append(out, seg)
		path = path[i+j+1:]
	}
	return out
}

func allowBody(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

func queryString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	default:
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
		return fmt.Sprint(v)
	}
}

func ensureLeadingSlash(p string) string {
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}

func resolveBaseURL(cfg *ProxySpec, s Server, doc *specDoc) string {
	for _, cand := range []string{cfg.BaseURL, s.Endpoint, doc.baseURL} {
		if v := strings.TrimSpace(cand); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	return ""
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

func clipText(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}
