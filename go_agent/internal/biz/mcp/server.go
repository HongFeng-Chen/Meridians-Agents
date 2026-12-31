package mcp

import (
	"context"
	"fmt"
	"go_agent/internal/pkg/principal"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// ListServers 服务列表（带运行状态与工具数）
func (u *UseCase) ListServers(ctx context.Context, f ServerFilter) ([]Server, error) {
	list, err := u.repo.ListServers(ctx, f)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return list, nil
	}
	ids := make([]uint64, 0, len(list))
	for i := range list {
		ids = append(ids, list[i].ID)
	}
	statuses := u.cache.GetStatuses(ctx, ids)
	for i := range list {
		list[i].Status = u.mergeStatus(list[i], statuses[list[i].ID])
	}
	return list, nil
}

// GetServer 服务详情（含工具明细）
func (u *UseCase) GetServer(ctx context.Context, id uint64) (*Server, error) {
	s, err := u.repo.GetServer(ctx, id)
	if err != nil {
		return nil, err
	}
	tools, err := u.repo.ListTools(ctx, ToolFilter{ServerID: id, Limit: 500})
	if err == nil {
		s.Tools = tools
		s.ToolCount = len(tools)
	}
	st, _ := u.cache.GetStatus(ctx, id)
	s.Status = u.mergeStatus(*s, st)
	return s, nil
}

// CreateServer 创建服务
func (u *UseCase) CreateServer(ctx context.Context, in ServerInput) (*Server, error) {
	if err := in.Normalize(); err != nil {
		return nil, err
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	// 归属默认取当前身份；系统内部调用（如平台内置服务）无 principal，
	// 落 default/public，并由 access.Register 决定跳过登记（兼容放行）。
	p := principal.From(ctx)
	ownerID, tenantID := "default", "public"
	if p != nil && strings.TrimSpace(p.SubjectID) != "" {
		ownerID = p.SubjectID
		if strings.TrimSpace(p.TenantID) != "" {
			tenantID = p.TenantID
		}
	}
	s := &Server{
		Name:                in.Name,
		Namespace:           in.Namespace,
		Transport:           in.Transport,
		Enabled:             enabled,
		Description:         in.Description,
		Endpoint:            in.Endpoint,
		Headers:             in.Headers,
		Command:             in.Command,
		Args:                in.Args,
		Env:                 in.Env,
		HealthCheckInterval: in.HealthCheckInterval,
		ProxyConfig:         in.ProxyConfig,
		OwnerID:             ownerID,
		TenantID:            tenantID,
	}
	if err := u.repo.CreateServer(ctx, s); err != nil {
		return nil, err
	}
	// 登记为资源（默认当前用户可用）；登记失败回滚，避免留下无法共享的孤儿服务。
	if u.access != nil {
		if _, err := u.access.Register(ctx, p, s.Name); err != nil {
			_ = u.repo.DeleteServer(ctx, s.ID)
			return nil, err
		}
	}
	return u.GetServer(ctx, s.ID)
}

// UpdateServer 更新服务；配置可能变了，先断开旧实例
func (u *UseCase) UpdateServer(ctx context.Context, id uint64, in ServerInput) (*Server, error) {
	cur, err := u.repo.GetServer(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := in.Normalize(); err != nil {
		return nil, err
	}
	// name 是资源授权锚点（mcp:<name>）：启用归属体系后不允许改名，
	// 否则共享授权与运行时判权都指向旧名字。与 resource 模型「归属不可改」同理。
	if u.access != nil && strings.TrimSpace(in.Name) != cur.Name {
		return nil, fmt.Errorf("%w: MCP 服务不允许改名（name 是共享授权锚点）", ErrInvalidServer)
	}
	enabled := cur.Enabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	cur.Name = in.Name
	cur.Namespace = in.Namespace
	cur.Transport = in.Transport
	cur.Enabled = enabled
	cur.Description = in.Description
	cur.Endpoint = in.Endpoint
	cur.Headers = in.Headers
	cur.Command = in.Command
	cur.Args = in.Args
	cur.Env = in.Env
	cur.HealthCheckInterval = in.HealthCheckInterval
	cur.ProxyConfig = in.ProxyConfig

	if err := u.repo.UpdateServer(ctx, cur); err != nil {
		return nil, err
	}
	_ = u.mgr.Disconnect(ctx, id)
	u.saveStatus(ctx, *cur, func(st *Status) {
		st.Running = false
		st.ErrorMsg = ""
		st.HTTPClient = ""
		st.ProtocolVersion = ""
	})
	return u.GetServer(ctx, id)
}

// DeleteServer 删除服务：断开实例、清理工具、向量与缓存
func (u *UseCase) DeleteServer(ctx context.Context, id uint64) error {
	s, err := u.repo.GetServer(ctx, id)
	if err != nil {
		return err
	}
	tools, err := u.repo.ListTools(ctx, ToolFilter{ServerID: id, Limit: 1000})
	if err != nil {
		return err
	}
	ids := make([]uint64, 0, len(tools))
	for _, t := range tools {
		ids = append(ids, t.ID)
	}

	_ = u.mgr.Disconnect(ctx, id)
	for _, t := range tools {
		if err := u.repo.DeleteTool(ctx, t.ID); err != nil {
			return err
		}
	}
	if len(ids) > 0 {
		if err := u.vec.Delete(ctx, ids); err != nil {
			log.Warn("删除工具向量失败", "server", s.Name, "err", err)
		}
		u.cache.DeleteTools(ctx, ids)
		u.cache.RemoveFromNamespace(ctx, s.EffectiveNamespace(), ids)
	}
	if err := u.repo.DeleteServer(ctx, id); err != nil {
		return err
	}
	// 注销资源授权（含共享清单）：服务删除后不应残留孤儿 grant。
	if u.access != nil {
		if err := u.access.Unregister(ctx, s.Name); err != nil {
			log.Warn("注销 MCP 服务资源失败", "server", s.Name, "err", err)
		}
	}
	u.cache.DeleteStatus(ctx, id)
	u.optMu.Lock()
	delete(u.clientOpts, id)
	u.optMu.Unlock()
	return nil
}

// SetServerEnabled 启停服务；停用时断开实例
func (u *UseCase) SetServerEnabled(ctx context.Context, id uint64, enabled bool) (*Server, error) {
	s, err := u.repo.GetServer(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := u.repo.SetServerEnabled(ctx, id, enabled); err != nil {
		return nil, err
	}
	if !enabled {
		_ = u.mgr.Disconnect(ctx, id)
		u.saveStatus(ctx, *s, func(st *Status) { st.Running = false; st.ErrorMsg = "" })
	}
	return u.GetServer(ctx, id)
}

// ConnectServer 建立连接（HTTP 模式使用运行时注入的 client）
func (u *UseCase) ConnectServer(ctx context.Context, id uint64) (Status, error) {
	s, err := u.repo.GetServer(ctx, id)
	if err != nil {
		return Status{}, err
	}
	if !s.Enabled {
		return Status{}, fmt.Errorf("%w: %s", ErrServerDisabled, s.Name)
	}
	// 代理没有长连接：连上 = 文档可解析 + 服务可达
	if s.Transport == TransportProxy {
		if err := u.proxy.Ping(ctx, *s); err != nil {
			u.markError(ctx, *s, err)
			return u.statusOf(ctx, *s), fmt.Errorf("代理服务 %s 不可用: %w", s.Name, err)
		}
		return u.saveStatus(ctx, *s, func(st *Status) {
			st.Running = true
			st.LastPingAt = time.Now()
			st.ErrorMsg = ""
			st.HTTPClient = describeClient(*s, u.options(id))
		}), nil
	}
	info, err := u.mgr.Connect(ctx, *s, u.options(id))
	if err != nil {
		u.markError(ctx, *s, err)
		return u.statusOf(ctx, *s), fmt.Errorf("连接 MCP 服务 %s 失败: %w", s.Name, err)
	}
	st := u.saveStatus(ctx, *s, func(st *Status) {
		st.Running = true
		st.LastPingAt = time.Now()
		st.ErrorMsg = ""
		st.ProtocolVersion = info.ProtocolVersion
		st.ServerVersion = info.Version
		st.HTTPClient = describeClient(*s, u.options(id))
	})
	return st, nil
}

// DisconnectServer 断开连接
func (u *UseCase) DisconnectServer(ctx context.Context, id uint64) (Status, error) {
	s, err := u.repo.GetServer(ctx, id)
	if err != nil {
		return Status{}, err
	}
	if err := u.mgr.Disconnect(ctx, id); err != nil {
		return Status{}, err
	}
	st := u.saveStatus(ctx, *s, func(st *Status) {
		st.Running = false
		st.HTTPClient = ""
		st.ProtocolVersion = ""
	})
	return st, nil
}

// PingServer 探活：未连接时先连接（用户点「探活」的预期是「让我知道现在通不通」）
func (u *UseCase) PingServer(ctx context.Context, id uint64) (Status, error) {
	s, err := u.repo.GetServer(ctx, id)
	if err != nil {
		return Status{}, err
	}
	if !s.Enabled {
		return Status{}, fmt.Errorf("%w: %s", ErrServerDisabled, s.Name)
	}
	if s.Transport == TransportProxy {
		if err := u.proxy.Ping(ctx, *s); err != nil {
			u.markError(ctx, *s, err)
			return u.statusOf(ctx, *s), err
		}
		return u.saveStatus(ctx, *s, func(st *Status) {
			st.Running = true
			st.LastPingAt = time.Now()
			st.ErrorMsg = ""
			st.HTTPClient = describeClient(*s, u.options(id))
		}), nil
	}
	cli, err := u.mgr.Ensure(ctx, *s, u.options(id))
	if err != nil {
		u.markError(ctx, *s, err)
		return u.statusOf(ctx, *s), err
	}
	if err := cli.Ping(ctx); err != nil {
		u.markError(ctx, *s, err)
		return u.statusOf(ctx, *s), err
	}
	st := u.saveStatus(ctx, *s, func(st *Status) {
		st.Running = true
		st.LastPingAt = time.Now()
		st.ErrorMsg = ""
		st.HTTPClient = describeClient(*s, u.options(id))
	})
	return st, nil
}

// SetClientOptions 运行时替换 http.Client 参数并重连（不落库）
func (u *UseCase) SetClientOptions(ctx context.Context, id uint64, opts ClientOptions) (Status, error) {
	s, err := u.repo.GetServer(ctx, id)
	if err != nil {
		return Status{}, err
	}
	if opts.TimeoutSec < 0 {
		opts.TimeoutSec = 0
	}
	u.optMu.Lock()
	u.clientOpts[id] = opts
	u.optMu.Unlock()

	cur := u.statusOf(ctx, *s)
	if !cur.Running {
		cur.HTTPClient = describeClient(*s, opts)
		return cur, nil
	}
	if _, err := u.mgr.Connect(ctx, *s, opts); err != nil {
		u.markError(ctx, *s, err)
		return u.statusOf(ctx, *s), fmt.Errorf("按新参数重连失败: %w", err)
	}
	st := u.saveStatus(ctx, *s, func(st *Status) {
		st.Running = true
		st.ErrorMsg = ""
		st.HTTPClient = describeClient(*s, opts)
	})
	return st, nil
}

// Namespaces 全部命名空间（前端过滤下拉）
func (u *UseCase) Namespaces(ctx context.Context) ([]string, error) {
	list, err := u.repo.ListServers(ctx, ServerFilter{Limit: 500})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(list))
	out := make([]string, 0, len(list))
	for _, s := range list {
		ns := s.EffectiveNamespace()
		if seen[ns] {
			continue
		}
		seen[ns] = true
		out = append(out, ns)
	}
	return out, nil
}

// options 取运行时覆盖项
func (u *UseCase) options(id uint64) ClientOptions {
	u.optMu.RLock()
	defer u.optMu.RUnlock()
	return u.clientOpts[id]
}

// statusOf 合并「Redis 里的持久状态」与「内存里的实时实例」
func (u *UseCase) statusOf(ctx context.Context, s Server) Status {
	st, _ := u.cache.GetStatus(ctx, s.ID)
	return u.mergeStatus(s, st)
}

func (u *UseCase) mergeStatus(s Server, st Status) Status {
	st.ServerID = s.ID
	st.ServerName = s.Name
	running := false
	if _, ok := u.mgr.Client(s.ID); ok {
		running = true
	}
	st.Running = running
	if running {
		if info, ok := u.mgr.Info(s.ID); ok {
			st.ProtocolVersion = info.ProtocolVersion
			st.ServerVersion = info.Version
		}
		if at, ok := u.mgr.ConnectedAt(s.ID); ok && st.LastPingAt.IsZero() {
			st.LastPingAt = at
		}
		if opts, ok := u.mgr.Options(s.ID); ok {
			st.HTTPClient = describeClient(s, opts)
		}
	} else {
		st.HTTPClient = ""
	}
	return st
}

// saveStatus 读旧状态 → 改字段 → 写回
func (u *UseCase) saveStatus(ctx context.Context, s Server, fn func(*Status)) Status {
	st, _ := u.cache.GetStatus(ctx, s.ID)
	st.ServerID = s.ID
	st.ServerName = s.Name
	fn(&st)
	u.cache.PutStatus(ctx, st)
	return st
}

// markError 记录失败状态（实例不可用）
func (u *UseCase) markError(ctx context.Context, s Server, err error) {
	u.saveStatus(ctx, s, func(st *Status) {
		st.Running = false
		st.ErrorMsg = err.Error()
		st.HTTPClient = ""
		st.ProtocolVersion = ""
	})
}

// describeClient 运行时客户端摘要（stdio 不涉及 http client）
func describeClient(s Server, opts ClientOptions) string {
	if s.Transport == TransportProxy {
		cfg, err := DecodeProxySpec(s.ProxyConfig)
		if err != nil {
			return "mode=proxy"
		}
		return fmt.Sprintf("mode=proxy auth=%s timeout=%dms ops=%d", cfg.Auth.Type, cfg.Request.TimeoutMS, len(cfg.Ops))
	}
	if s.Transport != TransportHTTP {
		return "mode=stdio"
	}
	timeout := opts.TimeoutSec
	if timeout <= 0 {
		timeout = 60
	}
	parts := []string{fmt.Sprintf("timeout=%ds", timeout)}
	if opts.ProxyURL != "" {
		parts = append(parts, "proxy="+opts.ProxyURL)
	}
	if opts.InsecureTLS {
		parts = append(parts, "insecure_tls")
	}
	return strings.Join(parts, " ")
}
