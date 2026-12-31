package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-kratos/kratos/v3/log"
)

// SyncTools 拉取远端工具清单并同步到 MySQL / Milvus / Redis
func (u *UseCase) SyncTools(ctx context.Context, id uint64) (*SyncResult, error) {
	s, err := u.repo.GetServer(ctx, id)
	if err != nil {
		return nil, err
	}
	res := &SyncResult{ServerID: id, ServerName: s.Name}
	if !s.Enabled {
		return res, fmt.Errorf("%w: %s", ErrServerDisabled, s.Name)
	}
	var tools []Tool
	if s.Transport == TransportProxy {
		// 代理：解析文档生成工具（不走 MCP 握手），并把解析快照回写配置
		built, cfg, base, perr := u.proxy.BuildTools(ctx, *s)
		if perr != nil {
			u.markError(ctx, *s, perr)
			return res, fmt.Errorf("解析代理文档失败: %w", perr)
		}
		tools = built
		if cfg != nil {
			cfg.BaseURL = base
			if encoded, eerr := EncodeProxySpec(cfg); eerr == nil {
				s.ProxyConfig = encoded
			}
			if strings.TrimSpace(s.Endpoint) == "" {
				s.Endpoint = base
			}
			if uerr := u.repo.UpdateServer(ctx, s); uerr != nil {
				log.Warn("回写代理配置失败", "server", s.Name, "err", uerr)
			}
		}
	} else {
		cli, err := u.mgr.Ensure(ctx, *s, u.options(id))
		if err != nil {
			u.markError(ctx, *s, err)
			return res, fmt.Errorf("连接 MCP 服务 %s 失败: %w", s.Name, err)
		}
		remote, err := cli.ListTools(ctx)
		if err != nil {
			u.markError(ctx, *s, err)
			return res, fmt.Errorf("拉取工具列表失败: %w", err)
		}
		tools = buildTools(*s, remote)
	}
	res.Fetched = len(tools)

	stat, saved, err := u.repo.UpsertTools(ctx, id, tools)
	if err != nil {
		return res, fmt.Errorf("写入工具表失败: %w", err)
	}
	res.Added, res.Updated, res.Removed = stat.Added, stat.Updated, stat.Removed

	// 新增/内容变化的工具需要重新向量化；失败只给警告，不影响元数据落库
	targets := make([]Tool, 0, len(saved))
	for _, t := range saved {
		if t.Enabled && !t.Vectorized {
			targets = append(targets, t)
		}
	}
	if err := u.pushVectors(ctx, targets); err != nil {
		res.Warning = err.Error()
	} else {
		res.Vectorized = len(targets)
	}

	// 缓存与命名空间索引
	_ = u.cache.PutTools(ctx, saved)
	if len(stat.RemovedIDs) > 0 {
		u.cache.DeleteTools(ctx, stat.RemovedIDs)
		u.cache.RemoveFromNamespace(ctx, s.EffectiveNamespace(), stat.RemovedIDs)
		if err := u.vec.Delete(ctx, stat.RemovedIDs); err != nil {
			log.Warn("删除失效工具向量失败", "server", s.Name, "err", err)
		}
	}
	u.cache.AddToNamespace(ctx, s.EffectiveNamespace(), idsOf(saved))

	u.saveStatus(ctx, *s, func(st *Status) {
		st.Running = true
		st.LastSyncAt = time.Now()
		st.LastPingAt = time.Now()
		st.ToolCount = len(saved)
		st.ErrorMsg = ""
		st.HTTPClient = describeClient(*s, u.options(id))
	})
	return res, nil
}

// PreviewProxy 解析 Swagger/OpenAPI 文档，返回接口清单（不落库，保存前预览用）。
func (u *UseCase) PreviewProxy(ctx context.Context, proxyConfig string) (*ProxyPreview, error) {
	cfg, err := DecodeProxySpec(proxyConfig)
	if err != nil {
		return nil, err
	}
	doc, base, err := u.proxy.Preview(ctx, Server{Transport: TransportProxy, ProxyConfig: proxyConfig}, cfg)
	if err != nil {
		return nil, err
	}
	return &ProxyPreview{
		BaseURL:  base,
		Title:    doc.title,
		Version:  doc.version,
		Ops:      doc.ops,
		Warnings: doc.warnings,
	}, nil
}

// SyncAll 同步全部启用的服务（单个失败不影响其它）
func (u *UseCase) SyncAll(ctx context.Context) ([]SyncResult, error) {
	servers, err := u.repo.ListServers(ctx, ServerFilter{Limit: 500})
	if err != nil {
		return nil, err
	}
	out := make([]SyncResult, 0, len(servers))
	for _, s := range servers {
		if !s.Enabled {
			continue
		}
		res, err := u.SyncTools(ctx, s.ID)
		if err != nil {
			out = append(out, SyncResult{ServerID: s.ID, ServerName: s.Name, Warning: err.Error()})
			continue
		}
		out = append(out, *res)
	}
	return out, nil
}

// ListTools 工具列表。OnlyAccessible=true 时只返回当前身份有权使用的服务下的工具。
func (u *UseCase) ListTools(ctx context.Context, f ToolFilter) ([]Tool, error) {
	if f.Limit <= 0 {
		f.Limit = defaultListLimit
	}
	var allowed map[uint64]bool
	var err error
	if f.OnlyAccessible {
		allowed, err = u.accessibleServerIDs(ctx)
		if err != nil {
			return nil, err
		}
	}
	list, err := u.repo.ListTools(ctx, f)
	if err != nil {
		return nil, err
	}
	return filterToolsByAccess(list, allowed), nil
}

// GetTool 工具详情
func (u *UseCase) GetTool(ctx context.Context, id uint64) (*Tool, error) {
	return u.repo.GetTool(ctx, id)
}

// ResolveTool 按「id 或唯一名」定位工具（CallTool 的入参口径）。
//
// 单独抽出来是给调用前的闸门用：审批要拿工具的风险等级与唯一名做绑定，
// 不能等到真正发请求时才知道调的是哪个工具。
func (u *UseCase) ResolveTool(ctx context.Context, toolID uint64, uniqueName string) (*Tool, error) {
	if toolID > 0 {
		return u.repo.GetTool(ctx, toolID)
	}
	if strings.TrimSpace(uniqueName) == "" {
		return nil, ErrToolNotFound
	}
	return u.repo.GetToolByUniqueName(ctx, uniqueName)
}

// SetToolEnabled 启停工具，并把状态同步进向量库（保证 is_enabled 标量可信）
func (u *UseCase) SetToolEnabled(ctx context.Context, id uint64, enabled bool) (*Tool, error) {
	if err := u.repo.SetToolEnabled(ctx, id, enabled); err != nil {
		return nil, err
	}
	t, err := u.repo.GetTool(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := u.pushVectors(ctx, []Tool{*t}); err != nil {
		// 向量同步失败不影响启停：召回结果还会按数据库的 enabled 过滤一次
		log.Warn("工具向量状态同步失败", "tool", t.UniqueName, "err", err)
		if enabled {
			_ = u.repo.MarkVectorized(ctx, []uint64{t.ID}, false)
			t.Vectorized = false
		}
	}
	_ = u.cache.PutTools(ctx, []Tool{*t})
	return t, nil
}

// UpdateToolPolicy 更新工具的幂等 / 审核设置。
//
// Idempotent：任务重试时是否保证幂等（false 则不查幂等记录，每次照常执行）。
// RequireApproval + Approvers：Agent 自动调用时是否需人工审核、由谁审核。
// 设置更新后同步刷新 Redis 缓存，避免旧缓存里的策略字段继续生效。
func (u *UseCase) UpdateToolPolicy(ctx context.Context, id uint64, idempotent, requireApproval bool, approvers []string) (*Tool, error) {
	t, err := u.repo.GetTool(ctx, id)
	if err != nil {
		return nil, err
	}
	clean := normalizeApprovers(approvers)
	if err := u.repo.UpdateToolPolicy(ctx, id, idempotent, requireApproval, clean); err != nil {
		return nil, err
	}
	t.Idempotent = idempotent
	t.RequireApproval = requireApproval
	t.Approvers = clean
	t.UpdatedAt = time.Now()
	_ = u.cache.PutTools(ctx, []Tool{*t})
	return t, nil
}

// normalizeApprovers 审核人用户名归一化：去空白、去空项、按小写去重、限制数量与长度。
func normalizeApprovers(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if utf8.RuneCountInString(name) > 128 {
			name = string([]rune(name)[:128])
		}
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, name)
		if len(out) >= 50 {
			break
		}
	}
	return out
}

// DeleteTool 删除工具（元数据、向量、缓存）
func (u *UseCase) DeleteTool(ctx context.Context, id uint64) error {
	t, err := u.repo.GetTool(ctx, id)
	if err != nil {
		return err
	}
	if err := u.repo.DeleteTool(ctx, id); err != nil {
		return err
	}
	if err := u.vec.Delete(ctx, []uint64{id}); err != nil {
		log.Warn("删除工具向量失败", "tool", t.UniqueName, "err", err)
	}
	u.cache.DeleteTools(ctx, []uint64{id})
	u.cache.RemoveFromNamespace(ctx, t.Namespace, []uint64{id})
	return nil
}

// SearchTools 语义召回工具：Milvus 取 id → Redis 取详情 → MySQL 兜底
func (u *UseCase) SearchTools(ctx context.Context, query string, limit int, namespace string) ([]SearchHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, ErrEmptyQuery
	}
	if limit <= 0 {
		limit = defaultTopK
	}
	if limit > maxTopK {
		limit = maxTopK
	}
	vecs, err := u.emb.Embed(ctx, []string{q})
	if err != nil {
		return nil, fmt.Errorf("查询向量化失败: %w", err)
	}
	if len(vecs) == 0 || len(vecs[0]) == 0 {
		return nil, fmt.Errorf("查询向量化返回空向量")
	}
	// 多取一些：禁用工具会在下面被过滤掉
	hits, err := u.vec.Search(ctx, vecs[0], limit*2, VectorFilter{
		Namespace:   strings.TrimSpace(namespace),
		EnabledOnly: true,
	})
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return nil, nil
	}

	ids := make([]uint64, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.ToolID)
	}
	cached, err := u.cache.GetTools(ctx, ids)
	if err != nil {
		cached = map[uint64]Tool{}
	}
	missing := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if _, ok := cached[id]; !ok {
			missing = append(missing, id)
		}
	}
	fromDB := make(map[uint64]Tool, len(missing))
	if len(missing) > 0 {
		list, err := u.repo.GetTools(ctx, missing)
		if err != nil {
			return nil, err
		}
		backfill := make([]Tool, 0, len(list))
		for _, t := range list {
			fromDB[t.ID] = t
			backfill = append(backfill, t)
		}
		_ = u.cache.PutTools(ctx, backfill) // 回填缓存，下次直接命中
	}

	// 语义召回也要遵守资源级可见性：管理面用 namespace 调用保持全量，
	// 聊天/创建 Agent 侧如接入召回则传入当前身份过滤。
	allowed, err := u.accessibleServerIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SearchHit, 0, limit)
	for _, h := range hits {
		t, ok := cached[h.ToolID]
		source := "redis"
		if !ok {
			t, ok = fromDB[h.ToolID]
			source = "mysql"
		}
		if !ok || !t.Enabled {
			continue
		}
		// allowed=nil（未启用访问控制）时不过滤；否则只保留有权服务的工具
		if allowed != nil && !allowed[t.ServerID] {
			continue
		}
		out = append(out, SearchHit{Tool: t, Score: h.Score, Source: source})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Stats 规模统计
func (u *UseCase) Stats(ctx context.Context) (Stats, error) {
	st, err := u.repo.Stats(ctx)
	if err != nil {
		return st, err
	}
	st.Running = u.mgr.Running()
	return st, nil
}
