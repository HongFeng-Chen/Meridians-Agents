package mcp

// API 代理执行引擎：Token 获取与缓存、请求构造、HTTP 调用。
//
// 设计要点：
//   - Token 按「服务 ID + 鉴权配置哈希」缓存，过期前复用，401 时失效重取一次；
//   - 请求构造由 tools.route 驱动：路径参数替换、查询参数、请求头、JSON/form 请求体；
//   - 未在文档里声明的参数：GET/DELETE 落 query，其余落 body —— 兼容「文档写得糙」的系统。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

const (
	// defaultProxyTimeout 未配置超时时的默认值
	defaultProxyTimeout = 30 * time.Second
	// maxProxyRespBytes 响应体读取上限（超出截断，避免撑爆上下文）
	maxProxyRespBytes = 256 << 10
	// defaultTokenTTL 拿不到过期时间时的 token 缓存时长
	defaultTokenTTL = 10 * time.Minute
	// tokenRefreshSkew 提前刷新窗口
	tokenRefreshSkew = 30 * time.Second
)

// proxyEngine Swagger 代理引擎（无状态，缓存放内存）。
type proxyEngine struct {
	tokens sync.Map // key: auth cache key → tokenEntry
	locks  sync.Map // key: auth cache key → *sync.Mutex（防并发重复换 token）

	clientOnce sync.Once
	httpClient *http.Client
}

type tokenEntry struct {
	token  string
	expire time.Time
}

func newProxyEngine() *proxyEngine { return &proxyEngine{} }

// client 按配置构造 http.Client（超时走配置，连接复用 default transport）。
//
// 出站校验：Swagger 代理打的是外部业务系统，地址完全来自管理面配置，
// 因此同样要过 egress 闸门（Dial 阶段 IP 校验 + 重定向校验）。
func (e *proxyEngine) client(cfg *ProxySpec) *http.Client {
	timeout := defaultProxyTimeout
	if cfg != nil && cfg.Request.TimeoutMS > 0 {
		timeout = time.Duration(cfg.Request.TimeoutMS) * time.Millisecond
	}
	e.clientOnce.Do(func() {
		e.httpClient = GuardedClient(defaultProxyTimeout, GuardOptions{})
	})
	c := *e.httpClient // 浅拷贝：共用连接池，只按服务改超时
	c.Timeout = timeout
	return &c
}

// BuildTools 解析文档并生成工具清单（每次同步都重新解析）。
//
// 返回的 cfg 已回填文档元信息与 ops 快照，base 为生效的服务地址；
// 调用方负责把 cfg 落库（见 UseCase.SyncTools）。
func (e *proxyEngine) BuildTools(ctx context.Context, s Server) ([]Tool, *ProxySpec, string, error) {
	cfg, err := DecodeProxySpec(s.ProxyConfig)
	if err != nil {
		return nil, nil, "", err
	}
	if err := cfg.Validate(); err != nil {
		return nil, nil, "", err
	}
	doc, err := e.loadSpec(ctx, s, cfg)
	if err != nil {
		return nil, nil, "", err
	}
	base := resolveBaseURL(cfg, s, doc)
	if base == "" {
		return nil, nil, "", fmt.Errorf("%w: 文档没有声明服务地址，请填写 base_url", ErrInvalidServer)
	}

	tools := make([]Tool, 0, len(doc.ops))
	for _, op := range doc.ops {
		desc := op.Description
		if desc == "" {
			desc = op.Summary
		}
		if desc == "" {
			desc = fmt.Sprintf("%s %s", op.Method, op.Path)
		}
		desc = fmt.Sprintf("%s（%s %s）", desc, op.Method, op.Path)
		if op.Deprecated {
			desc = "[已废弃] " + desc
		}
		tools = append(tools, Tool{
			ServerID:    s.ID,
			ToolName:    op.Name,
			UniqueName:  uniqueToolName(s.EffectiveNamespace(), op.Name),
			DisplayName: firstNonEmpty(op.Summary, op.Method+" "+op.Path),
			Description: desc,
			InputSchema: op.InputSchema(),
			Tags:        op.Tags,
			Enabled:     true,
			Version:     doc.version,
			Route:       op.RouteJSON(cfg.Request.BodyType),
		})
	}

	cfg.Ops = doc.ops
	cfg.SpecTitle = doc.title
	cfg.SpecVersion = doc.version
	cfg.FetchedAt = time.Now().Format(time.RFC3339)
	if len(doc.warnings) > 0 {
		log.Warn("代理文档解析告警", "server", s.Name, "warnings", strings.Join(doc.warnings, "; "))
	}
	return tools, cfg, base, nil
}

// Preview 仅预览解析结果（不落库）：返回接口清单与文档信息。
func (e *proxyEngine) Preview(ctx context.Context, s Server, cfg *ProxySpec) (*specDoc, string, error) {
	if err := cfg.Validate(); err != nil {
		return nil, "", err
	}
	doc, err := e.loadSpec(ctx, s, cfg)
	if err != nil {
		return nil, "", err
	}
	base := resolveBaseURL(cfg, s, doc)
	if base == "" {
		return nil, "", fmt.Errorf("%w: 文档没有声明服务地址，请填写 base_url", ErrInvalidServer)
	}
	doc.baseURL = base
	return doc, base, nil
}

// Call 执行一次代理调用。
func (e *proxyEngine) Call(ctx context.Context, s Server, t Tool, args map[string]any) (*CallResult, error) {
	start := time.Now()
	cfg, err := DecodeProxySpec(s.ProxyConfig)
	if err != nil {
		return nil, err
	}
	route, err := decodeProxyRoute(t.Route)
	if err != nil {
		return nil, err
	}
	base := resolveBaseURL(cfg, s, &specDoc{baseURL: cfg.BaseURL})
	if base == "" {
		return nil, fmt.Errorf("代理服务 %s 未配置 base_url，请先同步工具", s.Name)
	}
	spec, err := buildProxyRequest(cfg, route, base, args)
	if err != nil {
		return nil, err
	}

	// 请求构造闭包：401 重试时整体重建（body 在内存里，重建无成本）
	build := func() (*http.Request, error) {
		return e.newProxyRequest(ctx, s, cfg, spec)
	}
	req, err := build()
	if err != nil {
		return nil, err
	}
	resp, body, err := e.do(req, cfg)
	if err != nil {
		return nil, err
	}
	// 换来的 token 过期/被踢：失效后重取一次
	if resp.StatusCode == http.StatusUnauthorized && needsToken(cfg.Auth.Type) {
		e.invalidateToken(s.ID, cfg.Auth)
		if retry, rerr := build(); rerr == nil {
			if resp2, body2, err2 := e.do(retry, cfg); err2 == nil {
				resp, body = resp2, body2
			}
		}
	}

	out := &CallResult{ElapsedMs: time.Since(start).Milliseconds()}
	out.IsError = resp.StatusCode >= 400
	text := strings.TrimSpace(string(body))
	if text == "" {
		text = "（空响应体）"
	}
	out.Content = []ContentPart{{
		Type: "text",
		Text: fmt.Sprintf("HTTP %d %s\n%s", resp.StatusCode, http.StatusText(resp.StatusCode), text),
	}}
	if json.Valid(body) {
		out.Structured = text
	}
	return out, nil
}

// proxyRequest 组装好的代理请求描述（URL、请求头、请求体）。
type proxyRequest struct {
	method  string
	url     string
	headers map[string]string
	bodyArg any
	hasBody bool
}

// buildProxyRequest 把工具入参按 route 声明分配到 path / query / header / body，
// 再叠加配置层固定头与 query，拼出最终 URL 与请求描述。
func buildProxyRequest(cfg *ProxySpec, route *proxyRoute, base string, args map[string]any) (*proxyRequest, error) {
	path := route.Path
	query := url.Values{}
	headers := map[string]string{}
	for k, v := range cfg.Request.Headers {
		headers[k] = v
	}
	var bodyArg any
	hasBody := false
	extra := map[string]any{}
	for k, v := range args {
		if k == "body" {
			bodyArg, hasBody = v, true
			continue
		}
		matched := false
		for _, p := range route.Params {
			if p.Name != k {
				continue
			}
			matched = true
			switch p.In {
			case "path":
				path = replacePathParam(path, k, fmt.Sprint(v))
			case "query":
				query.Set(k, queryString(v))
			case "header":
				headers[k] = fmt.Sprint(v)
			}
			break
		}
		if !matched {
			extra[k] = v
		}
	}
	if miss := missingPathParams(path); len(miss) > 0 {
		return nil, fmt.Errorf("缺少路径参数: %s", strings.Join(miss, ", "))
	}
	if allowBody(route.Method) && len(extra) > 0 {
		if m, ok := bodyArg.(map[string]any); ok {
			merged := make(map[string]any, len(m)+len(extra))
			for k, v := range m {
				merged[k] = v
			}
			for k, v := range extra {
				if _, exists := merged[k]; !exists {
					merged[k] = v
				}
			}
			bodyArg = merged
			hasBody = true
		} else if bodyArg == nil || bodyArg == "" {
			bodyArg = extra
			hasBody = true
		}
	} else if !allowBody(route.Method) && len(extra) > 0 {
		for k, v := range extra {
			query.Set(k, queryString(v))
		}
	}
	// 配置层固定 query 不覆盖调用方显式传值
	for k, v := range cfg.Request.Query {
		if query.Get(k) == "" {
			query.Set(k, v)
		}
	}

	full := base + ensureLeadingSlash(path)
	if len(query) > 0 {
		full += "?" + query.Encode()
	}
	return &proxyRequest{
		method:  route.Method,
		url:     full,
		headers: headers,
		bodyArg: bodyArg,
		hasBody: hasBody,
	}, nil
}

// newProxyRequest 按请求描述构造 http.Request（含请求体编码、Accept 与鉴权头）。
func (e *proxyEngine) newProxyRequest(ctx context.Context, s Server, cfg *ProxySpec, spec *proxyRequest) (*http.Request, error) {
	req, err := http.NewRequest(spec.method, spec.url, nil)
	if err != nil {
		return nil, fmt.Errorf("请求构造失败: %w", err)
	}
	if spec.hasBody {
		if err := attachBody(req, spec.bodyArg, defaultStr(cfg.Request.BodyType, "json")); err != nil {
			return nil, err
		}
	}
	for k, v := range spec.headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	if err := e.applyAuth(ctx, s, cfg, req); err != nil {
		return nil, err
	}
	return req, nil
}

// Ping 探活：抓文档或 GET base_url。成功条件是拿得到 2xx/3xx/4xx（4xx 说明服务活着）。
func (e *proxyEngine) Ping(ctx context.Context, s Server) error {
	cfg, err := DecodeProxySpec(s.ProxyConfig)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	target := firstNonEmpty(cfg.BaseURL, s.Endpoint)
	if strings.TrimSpace(cfg.SpecText) == "" && cfg.SpecURL != "" {
		target = cfg.SpecURL
	}
	if target == "" {
		return fmt.Errorf("未配置 base_url 或 spec_url，无法探活")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "*/*")
	_ = e.applyAuth(ctx, s, cfg, req)
	resp, err := e.client(cfg).Do(req)
	if err != nil {
		return fmt.Errorf("代理地址不可达: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 500 {
		return fmt.Errorf("代理地址返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

// —— Token ——

// —— 请求辅助 ——
