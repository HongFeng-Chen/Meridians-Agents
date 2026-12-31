package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// applyAuth 按鉴权方案把凭证注入请求。
func (e *proxyEngine) applyAuth(ctx context.Context, s Server, cfg *ProxySpec, req *http.Request) error {
	a := cfg.Auth
	switch a.Type {
	case ProxyAuthNone, "":
		return nil
	case ProxyAuthStatic:
		req.Header.Set(defaultStr(a.Header, "Authorization"), a.Prefix+a.Token)
		return nil
	case ProxyAuthBasic:
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(a.Username+":"+a.Password)))
		return nil
	case ProxyAuthAPIKey:
		if a.In == "query" {
			q := req.URL.Query()
			q.Set(a.QueryName, a.Token)
			req.URL.RawQuery = q.Encode()
			return nil
		}
		req.Header.Set(defaultStr(a.Header, "X-API-Key"), a.Token)
		return nil
	case ProxyAuthLogin, ProxyAuthOAuth2:
		tk, err := e.token(ctx, s, cfg)
		if err != nil {
			return err
		}
		// 解码出来的配置可能没经过 Normalize（历史数据 / 外部写入），这里兜底前缀
		req.Header.Set(defaultStr(a.Header, "Authorization"), defaultStr(a.Prefix, "Bearer ")+tk)
		return nil
	default:
		return fmt.Errorf("%w: 未知鉴权类型 %s", ErrInvalidServer, a.Type)
	}
}

func needsToken(t string) bool { return t == ProxyAuthLogin || t == ProxyAuthOAuth2 }

// token 取缓存或用配置里的方案换新 token。
func (e *proxyEngine) token(ctx context.Context, s Server, cfg *ProxySpec) (string, error) {
	key := cfg.Auth.AuthCacheKey(s.ID)
	if v, ok := e.tokens.Load(key); ok {
		if te := v.(tokenEntry); te.token != "" && (te.expire.IsZero() || time.Now().Before(te.expire)) {
			return te.token, nil
		}
		e.tokens.Delete(key)
	}
	// 单飞：同一服务并发调用只换一次 token
	lv, _ := e.locks.LoadOrStore(key, &sync.Mutex{})
	mu := lv.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if v, ok := e.tokens.Load(key); ok {
		if te := v.(tokenEntry); te.token != "" && (te.expire.IsZero() || time.Now().Before(te.expire)) {
			return te.token, nil
		}
	}
	var (
		token  string
		expire time.Time
		err    error
	)
	switch cfg.Auth.Type {
	case ProxyAuthLogin:
		token, expire, err = e.loginToken(ctx, cfg)
	case ProxyAuthOAuth2:
		token, expire, err = e.oauthToken(ctx, cfg)
	default:
		return "", fmt.Errorf("%w: 该鉴权类型不需要 token", ErrInvalidServer)
	}
	if err != nil {
		return "", err
	}
	e.tokens.Store(key, tokenEntry{token: token, expire: expire})
	return token, nil
}

func (e *proxyEngine) invalidateToken(serverID uint64, a ProxyAuth) {
	e.tokens.Delete(a.AuthCacheKey(serverID))
}

// loginToken 调登录接口换 token：响应 JSON 里按 token_path 取值。
func (e *proxyEngine) loginToken(ctx context.Context, cfg *ProxySpec) (string, time.Time, error) {
	a := cfg.Auth
	body := a.LoginBody
	if strings.TrimSpace(body) == "" {
		body = `{"username":"${username}","password":"${password}"}`
	}
	body = strings.ReplaceAll(body, "${username}", a.Username)
	body = strings.ReplaceAll(body, "${password}", a.Password)

	req, err := http.NewRequestWithContext(ctx, defaultStr(a.LoginMethod, http.MethodPost), a.LoginURL, strings.NewReader(body))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("登录请求构造失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range a.LoginHeaders {
		req.Header.Set(k, v)
	}
	resp, raw, err := e.do(req, cfg)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("登录请求失败: %w", err)
	}
	if resp.StatusCode >= 400 {
		return "", time.Time{}, fmt.Errorf("登录失败：HTTP %d %s", resp.StatusCode, clipText(string(raw), 200))
	}
	token, expire, err := extractToken(raw, a.TokenPath, a.ExpirePath)
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expire, nil
}

// oauthToken client_credentials 换 token。
func (e *proxyEngine) oauthToken(ctx context.Context, cfg *ProxySpec) (string, time.Time, error) {
	a := cfg.Auth
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", a.ClientID)
	form.Set("client_secret", a.ClientSecret)
	if a.Scope != "" {
		form.Set("scope", a.Scope)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("token 请求构造失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, raw, err := e.do(req, cfg)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("token 请求失败: %w", err)
	}
	if resp.StatusCode >= 400 {
		return "", time.Time{}, fmt.Errorf("token 请求失败：HTTP %d %s", resp.StatusCode, clipText(string(raw), 200))
	}
	return extractToken(raw, firstNonEmpty(a.TokenPath, "access_token"), firstNonEmpty(a.ExpirePath, "expires_in"))
}

// extractToken 从响应取 token 与过期时间。
func extractToken(raw []byte, tokenPath, expirePath string) (string, time.Time, error) {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", time.Time{}, fmt.Errorf("鉴权响应不是 JSON: %s", clipText(string(raw), 120))
	}
	val := jsonPathGet(doc, tokenPath)
	token := str(val)
	if strings.TrimSpace(token) == "" {
		return "", time.Time{}, fmt.Errorf("鉴权响应里取不到 token（路径 %s）：%s", tokenPath, clipText(string(raw), 200))
	}
	expire := time.Now().Add(defaultTokenTTL)
	if expirePath != "" {
		if v := jsonPathGet(doc, expirePath); v != nil {
			if sec, ok := toFloat(v); ok && sec > 0 {
				switch {
				case sec > 1e12: // 毫秒时间戳
					expire = time.UnixMilli(int64(sec))
				case sec > 1e9: // 秒时间戳
					expire = time.Unix(int64(sec), 0)
				default: // 相对秒数
					expire = time.Now().Add(time.Duration(sec) * time.Second)
				}
			}
		}
	}
	if time.Until(expire) > tokenRefreshSkew {
		expire = expire.Add(-tokenRefreshSkew)
	}
	return token, expire, nil
}

// jsonPathGet 支持 a.b.c 与 a.b[0].c 的取值。
func jsonPathGet(doc any, path string) any {
	cur := doc
	for _, seg := range strings.Split(strings.TrimSpace(path), ".") {
		if seg == "" {
			continue
		}
		name := seg
		idx := -1
		if i := strings.Index(seg, "["); i > 0 && strings.HasSuffix(seg, "]") {
			name = seg[:i]
			idx, _ = strconv.Atoi(strings.TrimSuffix(seg[i+1:], "]"))
		}
		if name != "" {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil
			}
			cur = m[name]
		}
		if idx >= 0 {
			arr, ok := cur.([]any)
			if !ok || idx >= len(arr) {
				return nil
			}
			cur = arr[idx]
		}
	}
	return cur
}
