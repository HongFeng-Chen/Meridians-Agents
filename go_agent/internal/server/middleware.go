package server

import (
	"context"
	nethttp "net/http"
	"strconv"
	"strings"
	"time"

	"go_agent/internal/conf"
	"go_agent/internal/pkg/auth"
	"go_agent/internal/pkg/identity"
	"go_agent/internal/pkg/mediaauth"
	"go_agent/internal/pkg/metrics"
	"go_agent/internal/pkg/principal"
	"go_agent/internal/pkg/ratelimit"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/log"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/grpc/metadata"
)

// gate 网关策略集合：认证 + 限流。HTTP 与 gRPC 共用同一份实现，
// 保证两种协议的安全边界一致（不会出现「HTTP 要 token、gRPC 不要」的缺口）。
type gate struct {
	authOn   bool
	verifier *auth.Verifier
	header   string
	dev      identity.Info
	public   []string

	// external 外部身份适配器（V2 External Identity）：本地 HS256 验签失败后，
	// 依次尝试 JWKS / OIDC / Token Introspection / API Key。未配置时为 nil，
	// 行为与 V1 完全一致。
	external *principal.Resolver

	limiter      *ratelimit.Limiter
	writeLimiter *ratelimit.Limiter
}

// newGate 从配置构建网关策略。Security 为空时退化为「开发态 + 不限流」，
// 保持既有单机行为不变（配置里显式打开才生效，避免升级即断服务）。
func newGate(sec *conf.Security) *gate {
	a := sec.GetAuth()
	g := &gate{
		authOn: a.GetEnabled(),
		header: a.GetHeader(),
		dev: identity.Info{
			UserID:   firstNonEmpty(a.GetDevUser(), identity.DefaultUser),
			TenantID: firstNonEmpty(a.GetDevTenant(), identity.DefaultTenant),
			Auth:     "dev",
		},
		public: a.GetPublicPaths(),
	}
	// 登录端点本身必须免认证（不然鸡生蛋）：显式开启 login 才放行，
	// 关闭时走 404，不给未上线功能暴露攻击面的机会
	if a.GetLogin().GetEnabled() {
		g.public = append(g.public, "/api/auth/login")
	}

	static := make(map[string]identity.Info, len(a.GetStaticTokens()))
	for tok, id := range a.GetStaticTokens() {
		user, tenant, role := parseStaticIdentity(id)
		// 静态令牌第三段是角色：历史上只认 admin，现在也认 RBAC 角色
		// （operator / auditor / developer …），Admin 标记仍按管理员等价处理
		static[tok] = identity.Info{
			UserID:   firstNonEmpty(user, identity.DefaultUser),
			TenantID: firstNonEmpty(tenant, identity.DefaultTenant),
			Auth:     "static",
			Admin:    strings.EqualFold(role, "admin"),
			Roles:    roleList(role),
		}
	}
	g.verifier = auth.New(a.GetJwtSecret(), static)
	if g.header == "" {
		g.header = "Authorization"
	}
	if a.GetUserClaim() != "" {
		g.verifier.UserClaim = a.GetUserClaim()
	}
	if a.GetTenantClaim() != "" {
		g.verifier.TenantClaim = a.GetTenantClaim()
	}
	g.external = buildExternalIdentity(g.verifier)

	rl := sec.GetRateLimit()
	if rl.GetEnabled() {
		g.limiter = ratelimit.New(rl.GetQps(), int(rl.GetBurst()))
		writeQPS := rl.GetWriteQps()
		writeBurst := int(rl.GetWriteBurst())
		if writeQPS <= 0 {
			writeQPS = rl.GetQps()
			writeBurst = int(rl.GetBurst())
		}
		g.writeLimiter = ratelimit.New(writeQPS, writeBurst)
	}
	return g
}

// isPublic 白名单前缀匹配（探活、指标、内置 MCP 不需要令牌；附件走 filesHandler 自己的鉴权）
func (g *gate) isPublic(path string) bool {
	if path == "" {
		return false
	}
	for _, p := range g.public {
		if p == "" {
			continue
		}
		if p == path || strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// operation 取路由模板（如 /api/conversations/{id}/chat），
// 用于指标标签与限流 key —— 用模板而不是原始路径，避免 ID 造成标签爆炸。
func operation(ctx context.Context) string {
	if tr, ok := transport.FromServerContext(ctx); ok {
		if op := tr.Operation(); op != "" {
			return op
		}
	}
	return ""
}

// requestPath 取真实请求路径（HTTP），gRPC 回落到 operation
func requestPath(ctx context.Context) string {
	if req, ok := khttp.RequestFromServerContext(ctx); ok && req != nil && req.URL != nil {
		return req.URL.Path
	}
	return operation(ctx)
}

// token 取请求携带的令牌：HTTP 读请求头，gRPC 读 metadata。
func (g *gate) token(ctx context.Context) string {
	if req, ok := khttp.RequestFromServerContext(ctx); ok && req != nil {
		return auth.TokenFromHeader(req.Header.Get(g.header))
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vs := md.Get(strings.ToLower(g.header)); len(vs) > 0 {
			return auth.TokenFromHeader(vs[0])
		}
		if vs := md.Get("authorization"); len(vs) > 0 {
			return auth.TokenFromHeader(vs[0])
		}
	}
	return ""
}

// allowMedia 附件静态访问判定（/api/files/ 是原始 net/http 路由，不经过上面的中间件）。
//
// 顺序：
//  1. 认证关闭（开发态）→ 放行，保持「打开就能看图」；
//  2. 地址带有效签名 → 放行。签名由服务端在读消息时补上，浏览器拿到的是
//     /api/files/…?sig=…，<img src> 照用；
//  3. 带有效令牌 → 放行（请求头，或 <img> 用的 ?token=）。
//
// 三条都不满足就 401。这样「拿到别人的附件地址」不再等于「能读别人的附件」，
// 前提是地址里的签名只对那一个路径有效。
func (g *gate) allowMedia(r *nethttp.Request) bool {
	if g == nil || !g.authOn {
		return true
	}
	if mediaauth.Verify(r.URL.Path, r.URL.Query().Get("sig")) {
		return true
	}
	tok := auth.TokenFromHeader(r.Header.Get(g.header))
	if tok == "" {
		tok = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if tok == "" {
		return false
	}
	_, err := g.verifier.Verify(tok)
	return err == nil
}

// middleware 组装认证中间件。认证失败返回 401（不区分「令牌缺失」与「令牌无效」，
// 避免给攻击者提供枚举信息）。
func (g *gate) middleware() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if !g.authOn {
				// 开发态：身份固定为 dev，但只有回环请求才被视为「本机管理员」。
				// 这样 AUTH_ENABLED=false + 0.0.0.0 监听时，公网请求拿不到管理面权限。
				info := g.dev
				info.Local = isLoopbackCtx(ctx)
				ctx = identity.With(ctx, info)
				return next(principal.With(ctx, principal.FromIdentity(info)), req)
			}
			if g.isPublic(requestPath(ctx)) {
				info := g.dev
				info.Local = isLoopbackCtx(ctx)
				ctx = identity.With(ctx, info)
				return next(principal.With(ctx, principal.FromIdentity(info)), req)
			}
			tok := g.token(ctx)
			info, err := g.verifier.Verify(tok)
			if err != nil && g.external != nil {
				// 本地验签不认识这个凭证：交给外部 IdP 适配器（JWKS / Introspection / API Key）。
				// 失败时仍按 401 统一口径，不把「哪个 provider 失败」透给调用方。
				if p, perr := g.external.Resolve(ctx, tok); perr == nil {
					info, err = p.IdentityInfo(), nil
				}
			}
			if err != nil {
				return nil, kerrors.Unauthorized("UNAUTHENTICATED", "未认证："+err.Error())
			}
			ctx = identity.With(ctx, info)
			return next(principal.With(ctx, principal.FromIdentity(info)), req)
		}
	}
}

// rateLimit 限流中间件：维度 = 租户 + 路由模板；超限返回 429 并带 Retry-After。
func (g *gate) rateLimit() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if g.limiter == nil {
				return next(ctx, req)
			}
			op := operation(ctx)
			if g.isPublic(requestPath(ctx)) || op == "" {
				return next(ctx, req)
			}
			lim := g.limiter
			if isWriteMethod(ctx) {
				lim = g.writeLimiter
			}
			key := identity.TenantID(ctx) + "|" + op
			if ok, wait := lim.Allow(key); !ok {
				if w, has := khttp.ResponseWriterFromServerContext(ctx); has && w != nil {
					secs := int(wait.Seconds())
					if secs < 1 {
						secs = 1
					}
					w.Header().Set("Retry-After", strconv.Itoa(secs))
				}
				metrics.Default.Inc("gateway_ratelimit_rejected_total", metrics.Labels{"route": op})
				return nil, kerrors.New(429, "TOO_MANY_REQUESTS", "请求过于频繁，请稍后重试")
			}
			return next(ctx, req)
		}
	}
}

// isWriteMethod 判断是否写请求（gRPC 一律按读算，靠并发与预算兜底）
func isWriteMethod(ctx context.Context) bool {
	if req, ok := khttp.RequestFromServerContext(ctx); ok && req != nil {
		switch req.Method {
		case "POST", "PUT", "PATCH", "DELETE":
			return true
		}
	}
	return false
}

// metricsMiddleware 采集 HTTP/gRPC 请求量与时延。
// status 从返回的错误里取（kratos 的 error.Code 即 HTTP 状态码），
// 成功固定 200/0 —— 不劫持 ResponseWriter，避免与 kratos 的编码器打架。
func metricsMiddleware(reg *metrics.Registry) middleware.Middleware {
	reg.Describe("http_server_requests_total", "服务端请求总数（按路由/方法/状态）", metrics.TypeCounter)
	reg.Describe("http_server_request_duration_seconds", "服务端请求耗时（秒）", metrics.TypeHistogram)
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			begin := time.Now()
			op := operation(ctx)
			if op == "" {
				op = "unknown"
			}
			labels := metrics.Labels{"route": op, "method": httpMethod(ctx)}
			resp, err := next(ctx, req)
			labels["status"] = statusLabel(err)
			reg.Inc("http_server_requests_total", labels)
			reg.Observe("http_server_request_duration_seconds", metrics.Labels{"route": op}, time.Since(begin).Seconds())
			return resp, err
		}
	}
}

// accessLog 结构化访问日志：一条请求一行，带身份、路由、耗时与错误。
// 探活与指标端点不记日志（会被探针刷屏）。
func accessLog() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			begin := time.Now()
			resp, err := next(ctx, req)
			path := requestPath(ctx)
			if path == "/metrics" || path == "/healthz" {
				return resp, err
			}
			id := identity.From(ctx)
			attrs := []any{
				"method", httpMethod(ctx),
				"route", operation(ctx),
				"path", path,
				"status", statusLabel(err),
				"latency_ms", time.Since(begin).Milliseconds(),
				"user", id.UserID,
				"tenant", id.TenantID,
			}
			if err != nil {
				attrs = append(attrs, "err", err.Error())
				log.Warn("request", attrs...)
			} else {
				log.Info("request", attrs...)
			}
			return resp, err
		}
	}
}

func httpMethod(ctx context.Context) string {
	if req, ok := khttp.RequestFromServerContext(ctx); ok && req != nil {
		return req.Method
	}
	return "GRPC"
}

// statusLabel 错误 → 状态码标签；kratos 的 Error.Code 就是 HTTP 码。
func statusLabel(err error) string {
	if err == nil {
		return "200"
	}
	return strconv.Itoa(int(kerrors.FromError(err).Code))
}

// roleList 静态令牌的角色段转角色列表（空段 = 无角色 → 默认 user）
func roleList(role string) []string {
	role = strings.TrimSpace(role)
	if role == "" {
		return nil
	}
	return []string{role}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
