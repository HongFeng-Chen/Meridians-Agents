package agentfactory

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// ListDefs 定义列表
func (u *UseCase) ListDefs(ctx context.Context, f DefFilter) ([]AgentDef, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	return u.repo.ListDefs(ctx, f)
}

// GetDef 详情（缓存优先）
func (u *UseCase) GetDef(ctx context.Context, id uint64) (*AgentDef, error) {
	if def, ok := u.cache.GetDef(ctx, id); ok {
		return def, nil
	}
	def, err := u.repo.GetDef(ctx, id)
	if err != nil {
		return nil, err
	}
	u.cache.SetDef(ctx, def)
	return def, nil
}

// loadDefByKey 按标识加载（委派/提交任务用），停用的直接拒
func (u *UseCase) loadDefByKey(ctx context.Context, key string) (*AgentDef, error) {
	def, err := u.repo.GetDefByKey(ctx, strings.TrimSpace(strings.ToLower(key)))
	if err != nil {
		return nil, err
	}
	if def == nil {
		return nil, ErrDefNotFound
	}
	return def, nil
}

// CreateDef 人工低代码创建
func (u *UseCase) CreateDef(ctx context.Context, in AgentInput) (*AgentDef, error) {
	return u.Factory().Create(ctx, SourceManual, in)
}

// UpdateDef 更新定义（版本 +1，白名单重新校验，向量与缓存同步刷新）
func (u *UseCase) UpdateDef(ctx context.Context, id uint64, in AgentInput) (*AgentDef, error) {
	old, err := u.repo.GetDef(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := in.Normalize(u.opt.DefaultMaxTurns); err != nil {
		return nil, err
	}
	for _, c := range in.Capabilities {
		ok, err := u.catalog.Known(ctx, c)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrCapabilityDeny, c)
		}
	}
	// 护栏 4（沙箱不可委派）已在 in.Normalize → ValidateSandboxCaps 内统一校验
	// 角色引用校验（成员 / 监察 / 风险 Agent）
	if err := u.validateRoleRefs(ctx, in); err != nil {
		return nil, err
	}
	// key 冲突检查
	if in.AgentKey != old.AgentKey {
		if exists, err := u.repo.GetDefByKey(ctx, in.AgentKey); err != nil {
			return nil, err
		} else if exists != nil && exists.ID != id {
			return nil, fmt.Errorf("%w: 标识 %q 已被占用", ErrDefExists, in.AgentKey)
		}
	}

	def := *old
	def.AgentKey = in.AgentKey
	def.Name = in.Name
	def.Description = in.Description
	def.System = in.System
	def.LLMModel = in.LLMModel
	def.LLMSource = in.LLMSource
	def.GraphType = in.GraphType
	def.AutoCompose = in.AutoCompose
	def.Capabilities = in.Capabilities
	def.Middlewares = in.Middlewares
	def.MaxTurns = in.MaxTurns
	def.Sandbox = in.Sandbox
	def.Role = in.Role
	def.Orchestration = in.Orchestration
	def.Members = in.Members
	def.Flow = in.Flow
	def.SupervisorKey = in.SupervisorKey
	def.SupervisionScope = in.SupervisionScope
	def.RiskAgentKey = in.RiskAgentKey
	def.RequireApproval = in.RequireApproval
	def.ApprovalTimeoutHours = in.ApprovalTimeoutHours
	def.RiskPauseLevel = in.RiskPauseLevel
	def.AutoRun = in.AutoRun
	def.CronExpr = in.CronExpr
	def.CronInput = in.CronInput
	// 定时运行：关闭时清空调度时间；开启时重算下次触发
	if def.AutoRun {
		def.NextRunAt = nextRunTime(def.CronExpr, time.Now())
	} else {
		def.NextRunAt = time.Time{}
	}
	def.Version++
	if err := u.repo.UpdateDef(ctx, &def); err != nil {
		return nil, err
	}
	// 生成配置快照（内容没变则复用最新一条）：已提交的任务继续跑旧快照，
	// 新任务钉新快照，审计链因此可复现。
	if _, serr := u.publishSnapshot(ctx, &def); serr != nil {
		u.warn("Agent 快照生成失败", "agent", def.AgentKey, "err", serr)
	}
	if err := u.pushDefVectors(ctx, &def); err != nil {
		u.warn("Agent 向量更新失败", "key", def.AgentKey, "err", err)
	}
	u.cache.SetDef(ctx, &def)
	return &def, nil
}

// DeleteDef 删除（连带向量与缓存；任务历史保留，agent_key 冗余在任务上）
func (u *UseCase) DeleteDef(ctx context.Context, id uint64) error {
	def, err := u.repo.GetDef(ctx, id)
	if err != nil {
		return err
	}
	if err := u.repo.DeleteDef(ctx, id); err != nil {
		return err
	}
	if def.Vectorized {
		if err := u.vec.Delete(ctx, []uint64{id}); err != nil {
			u.warn("删除 Agent 向量失败", "id", id, "err", err)
		}
	}
	u.cache.DeleteDefs(ctx, []uint64{id})
	return nil
}

// ToggleDef 启停（关闭沙箱也走这里：sandbox 随 UpdateDef 调整）
func (u *UseCase) ToggleDef(ctx context.Context, id uint64, enabled bool) (*AgentDef, error) {
	if err := u.repo.SetDefEnabled(ctx, id, enabled); err != nil {
		return nil, err
	}
	def, err := u.repo.GetDef(ctx, id)
	if err != nil {
		return nil, err
	}
	u.cache.SetDef(ctx, def)
	return def, nil
}

// Capabilities 当前全部可用能力（前端白名单选择器 + LLM 提示词共用）
func (u *UseCase) Capabilities(ctx context.Context) ([]CapabilitySchema, error) {
	return u.catalog.Schemas(ctx)
}

// SearchDefs 语义召回：需求 → 最匹配的 Agent 定义
func (u *UseCase) SearchDefs(ctx context.Context, query string, limit int) ([]DefHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("查询内容必填")
	}
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	if err := u.ensureVectorStore(ctx); err != nil {
		return nil, err
	}
	vecs, err := u.emb.Embed(ctx, []string{query})
	if err != nil {
		return nil, fmt.Errorf("查询向量化失败: %w", err)
	}
	hits, err := u.vec.Search(ctx, vecs[0], limit, VectorFilter{Enabled: boolPtr(true)})
	if err != nil {
		return nil, fmt.Errorf("Agent 向量检索失败: %w", err)
	}
	if len(hits) == 0 {
		return []DefHit{}, nil
	}
	ids := make([]uint64, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.AgentID)
	}
	defs, err := u.repo.ListDefs(ctx, DefFilter{IDs: ids, Limit: len(ids)})
	if err != nil {
		return nil, err
	}
	byID := make(map[uint64]AgentDef, len(defs))
	for _, d := range defs {
		byID[d.ID] = d
	}
	out := make([]DefHit, 0, len(hits))
	for _, h := range hits {
		d, ok := byID[h.AgentID]
		if !ok {
			continue // 向量与库短暂不一致，跳过
		}
		out = append(out, DefHit{Agent: d, Score: h.Score, Source: "milvus"})
	}
	return out, nil
}

// DefHit 语义召回命中
type DefHit struct {
	Agent  AgentDef `json:"agent"`
	Score  float64  `json:"score"`
	Source string   `json:"source"`
}

// pushDefVectors 定义写入向量注册表
func (u *UseCase) pushDefVectors(ctx context.Context, def *AgentDef) error {
	if err := u.ensureVectorStore(ctx); err != nil {
		return fmt.Errorf("Agent 向量集合不可用: %w", err)
	}
	vecs, err := u.emb.Embed(ctx, []string{def.EmbeddingText()})
	if err != nil {
		return fmt.Errorf("Agent 向量化失败: %w", err)
	}
	if err := u.vec.Upsert(ctx, []AgentDef{*def}, vecs); err != nil {
		return err
	}
	_ = u.repo.MarkDefsVectorized(ctx, []uint64{def.ID}, true)
	def.Vectorized = true
	return nil
}

// SyncAllVectors 全量修复向量注册表（增删改都即时同步，此接口兜底）
func (u *UseCase) SyncAllVectors(ctx context.Context) (int, error) {
	defs, err := u.repo.ListDefs(ctx, DefFilter{Enabled: boolPtr(true), Limit: 1000})
	if err != nil {
		return 0, err
	}
	if len(defs) == 0 {
		return 0, nil
	}
	if err := u.ensureVectorStore(ctx); err != nil {
		return 0, err
	}
	texts := make([]string, 0, len(defs))
	for _, d := range defs {
		texts = append(texts, d.EmbeddingText())
	}
	vecs, err := u.emb.Embed(ctx, texts)
	if err != nil {
		return 0, fmt.Errorf("批量向量化失败: %w", err)
	}
	if err := u.vec.Upsert(ctx, defs, vecs); err != nil {
		return 0, err
	}
	ids := make([]uint64, 0, len(defs))
	for _, d := range defs {
		ids = append(ids, d.ID)
	}
	_ = u.repo.MarkDefsVectorized(ctx, ids, true)
	return len(defs), nil
}

func (u *UseCase) ensureVectorStore(ctx context.Context) error {
	u.vecMu.Lock()
	defer u.vecMu.Unlock()
	if u.vecInit {
		return nil
	}
	if err := u.vec.EnsureCollection(ctx); err != nil {
		return err
	}
	u.vecInit = true
	return nil
}
