package llm

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"go_agent/internal/conf"
	"go_agent/internal/pkg/metrics"
	"go_agent/internal/pkg/trace"

	"github.com/go-kratos/kratos/v3/log"
)

// Manager 多数据源管理器：实现 rag.Chatter / graphrag.Chatter，
// 同时提供数据源的在线管理能力与 LLM 调用历史记录。
type Manager struct {
	repo     ProviderRepo
	fallback *Client
	calls    CallRepo
	// cost 成本记账端口（可为 nil：只打 Prometheus 指标，不落 usage_records）
	cost CostSink

	ttl time.Duration

	// 计价（元 / 百万 token）：用于 /metrics 的成本估算与告警
	priceIn  float64
	priceOut float64

	// 熔断：按数据源统计连续失败次数，超过阈值后冷却一段时间不再尝试，
	// 避免「上游已经挂了还每个请求都去撞一次 → 全量走 fallback」。
	brkMu sync.Mutex
	brk   map[string]*breaker

	mu       sync.RWMutex
	cache    []Provider
	cachedAt time.Time
	loaded   bool
}

// breaker 单个数据源的熔断状态
type breaker struct {
	fails     int
	openUntil time.Time
}

// 熔断参数：连续失败 5 次 → 冷却 30s
const (
	breakerThreshold = 5
	breakerCooldown  = 30 * time.Second
)

// NewManager 构建数据源管理器并在 MySQL 为空时用 conf 播种一个 default 数据源。
//
// 启动阶段任何存储异常都只告警：解析侧有 conf 兜底，业务不因管理面不可用而中断。
// calls 为调用历史仓库（可为 nil：不记录历史）；cost 为成本记账端口（可为 nil）。
func NewManager(c *conf.Data, sec *conf.Security, repo ProviderRepo, calls CallRepo, cost CostSink) *Manager {
	lc := c.GetLlm()
	ttl := lc.GetReloadTTL().AsDuration()
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	timeout := 120 * time.Second
	if lc.GetHttpTimeout() != nil && lc.GetHttpTimeout().AsDuration() > 0 {
		timeout = lc.GetHttpTimeout().AsDuration()
	}
	b := sec.GetBudget()
	m := &Manager{
		repo:     repo,
		fallback: NewClient(lc),
		calls:    calls,
		cost:     cost,
		ttl:      ttl,
		priceIn:  b.GetInputPricePerM(),
		priceOut: b.GetOutputPricePerM(),
		brk:      make(map[string]*breaker, 4),
	}
	m.seed(context.Background(), lc, timeout)
	return m
}

// seed 表为空时，把 conf 里的 llm 配置落成一个名为 default 的数据源，
// 保证「配置迁到 MySQL」不需要人工先插数据。
func (m *Manager) seed(ctx context.Context, lc *conf.Data_LLM, timeout time.Duration) {
	if m.repo == nil || strings.TrimSpace(lc.GetBaseURL()) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	list, err := m.repo.List(ctx)
	if err != nil {
		log.Error("[llm] 读取数据源失败，暂时使用配置文件兜底", "err", err)
		return
	}
	if len(list) > 0 {
		return
	}
	p := &Provider{
		Name:         "default",
		Kind:         KindCustom,
		BaseURL:      strings.TrimRight(strings.TrimSpace(lc.GetBaseURL()), "/"),
		APIKey:       strings.TrimSpace(lc.GetApiKey()),
		Models:       nonEmpty([]string{strings.TrimSpace(lc.GetModel())}),
		DefaultModel: strings.TrimSpace(lc.GetModel()),
		Temperature:  lc.GetTemperature(),
		TimeoutSec:   int(timeout.Seconds()),
		Enabled:      true,
		IsDefault:    true,
		Priority:     100,
		Scenes:       []string{SceneGeneral},
		Description:  "由 config.yaml 的 data.llm 块自动播种",
	}
	if err := m.repo.Create(ctx, p); err != nil {
		log.Error("[llm] 播种默认数据源失败", "err", err)
		return
	}
	log.Info("[llm] 已用配置播种默认数据源", "name", p.Name, "model", p.Model())
}

// —— Chatter 实现 ——

// Chat 使用默认数据源对话
func (m *Manager) Chat(ctx context.Context, system, user string) (string, error) {
	return m.chat(ctx, "", system, user, -1)
}

// ChatTemp 指定温度对话
func (m *Manager) ChatTemp(ctx context.Context, system, user string, temperature float64) (string, error) {
	return m.chat(ctx, "", system, user, temperature)
}

// ChatVision 带图片对话（图片为 data URI 或 https URL）。
// 走候选链路调用；模型不支持视觉时自动降级为纯文本重试（不报错，只是"看不见图"）。
func (m *Manager) ChatVision(ctx context.Context, system, user string, images []string) (string, error) {
	return m.chatWithOpt(ctx, "", system, user, -1, CallOptions{Images: images})
}

// ChatScene 按场景路由（rag / graph / extract / memory），失败自动切下一个数据源
func (m *Manager) ChatScene(ctx context.Context, scene, system, user string) (string, error) {
	return m.chat(ctx, scene, system, user, -1)
}

// ChatSource 指定数据源对话（Agent 默认模型数据源用）：
// name 命中启用数据源则优先调用；未命中或调用失败时回退默认链路
// （default 优先 → 其他启用源按优先级 → conf 兜底），保证业务不因单源故障中断。
func (m *Manager) ChatSource(ctx context.Context, name, system, user string, temperature float64) (string, error) {
	return m.ChatOpts(ctx, ChatOptions{Source: name, Temperature: temperature, System: system, User: user})
}

// ChatOpts 统一调用通道：数据源/场景路由 + 温度 + max_tokens + JSON 模式。
// JSONMode 开启时若数据源不支持 response_format（400 且报文提到该字段），
// 自动去掉该参数重试一次，保证老网关不被卡死。
func (m *Manager) ChatOpts(ctx context.Context, o ChatOptions) (string, error) {
	out, err := m.chatOpts(ctx, o, true)
	if err != nil && o.JSONMode && looksUnsupportedOption(err) {
		log.Warn("[llm] 数据源不支持 response_format，降级为普通文本输出重试",
			"source", o.Source, "scene", o.Scene, "err", err)
		noJSON := o
		noJSON.JSONMode = false
		out, err = m.chatOpts(ctx, noJSON, false)
	}
	return out, err
}

func (m *Manager) chatOpts(ctx context.Context, o ChatOptions, allowJSON bool) (string, error) {
	opt := CallOptions{MaxTokens: o.MaxTokens, Images: o.Images}
	if o.JSONMode && allowJSON {
		opt.JSONMode = true
	}

	// 指定数据源：命中启用源则直接调用（失败落回默认链路）
	if name := strings.TrimSpace(o.Source); name != "" {
		for _, p := range m.snapshot(ctx) {
			if p.Name != name || !p.Enabled || p.Model() == "" || strings.TrimSpace(p.BaseURL) == "" {
				continue
			}
			temp := o.Temperature
			if temp < 0 {
				temp = p.Temperature
			}
			out, err := m.callOnce(ctx, o.Scene, p.Name, p.Model(), temp, o.System, o.User, opt,
				func() (string, Usage, error) {
					return m.clientFor(p).ChatDetailedOpts(ctx, o.System, o.User, temp, opt)
				})
			if err == nil {
				return out, nil
			}
			log.Warn("[llm] 指定数据源调用失败，回退默认数据源", "provider", p.Name, "model", p.Model(), "err", err)
			break
		}
	}
	return m.chatWithOpt(ctx, o.Scene, o.System, o.User, o.Temperature, opt)
}

// chatWithOpt 候选数据源顺序调用 + conf 兜底（chat 的带参版本）。
// 带图片（opt.Images）且全部失败时，降级为纯文本再试一轮 ——
// 兜底模型可能不支持视觉内容，文本回答好过整体失败。
func (m *Manager) chatWithOpt(ctx context.Context, scene, system, user string, temperature float64, opt CallOptions) (string, error) {
	out, err := m.chatWithOptOnce(ctx, scene, system, user, temperature, opt)
	if err != nil && len(opt.Images) > 0 {
		log.Warn("[llm] 带图调用失败，降级为纯文本重试（模型可能不支持视觉）",
			"scene", sceneOr(scene), "images", len(opt.Images), "err", err)
		noImg := opt
		noImg.Images = nil
		return m.chatWithOptOnce(ctx, scene, system, user, temperature, noImg)
	}
	return out, err
}

func (m *Manager) chatWithOptOnce(ctx context.Context, scene, system, user string, temperature float64, opt CallOptions) (string, error) {
	var lastErr error
	for _, p := range m.candidates(scene) {
		// 熔断中的数据源直接跳过：上游已经挂了，再撞一次只会拖慢请求
		if !m.available(p.Name) {
			continue
		}
		temp := temperature
		if temp < 0 {
			temp = p.Temperature
		}
		name, model := p.Name, p.Model()
		out, err := m.callOnce(ctx, scene, name, model, temp, system, user, opt,
			func() (string, Usage, error) {
				return m.clientFor(p).ChatDetailedOpts(ctx, system, user, temp, opt)
			})
		m.mark(name, err == nil)
		if err == nil {
			return out, nil
		}
		lastErr = err
		log.Warn("[llm] 数据源调用失败，尝试下一个", "provider", name, "model", model, "err", err)
	}
	if m.fallback != nil && strings.TrimSpace(m.fallback.Model()) != "" {
		temp := temperature
		if temp < 0 {
			temp = m.fallback.temp
		}
		out, err := m.callOnce(ctx, scene, "fallback", m.fallback.Model(), temp, system, user, opt,
			func() (string, Usage, error) {
				return m.fallback.ChatDetailedOpts(ctx, system, user, temp, opt)
			})
		if err == nil {
			return out, nil
		} else if lastErr == nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", ErrNoProvider
}

// callOnce 一次真实的模型请求：埋点 + 记账 + 调用本体收敛在一处。
// 主链路、指定数据源、conf 兜底三条路径共用它，所以「一个 llm.chat span
// 对应一次真实请求」在所有入口都成立（重试/降级各成一条 span）。
func (m *Manager) callOnce(ctx context.Context, scene, provider, model string, temp float64, system, user string, opt CallOptions, call func() (string, Usage, error)) (string, error) {
	start := time.Now()
	_, span := trace.Start(ctx, "llm.chat",
		trace.String(trace.AttrKind, trace.KindLLM),
		trace.String(trace.AttrLLMModel, model),
		trace.String(trace.AttrLLMSource, provider),
		trace.String(trace.AttrLLMPurpose, MetaFrom(ctx).Purpose))
	span.Set("llm.temperature", temp)
	span.Set("llm.json_mode", opt.JSONMode)
	out, usage, err := call()
	cost := time.Since(start)
	// 事务性埋点：token / 成本的属性名与 usage_records 口径一致，
	// 「单任务成本」看板与 trace 树可以相互对账
	span.Set(trace.AttrLLMPromptTok, usage.PromptTokens)
	span.Set(trace.AttrLLMComplTok, usage.CompletionTokens)
	span.Set("llm.duration_ms", cost.Milliseconds())
	m.record(ctx, provider, model, sceneOr(scene), temp, system, user, out, usage, cost, err)
	span.End(err)
	return out, err
}

// available 该数据源当前是否可尝试（熔断打开期间直接跳过）。
func (m *Manager) available(name string) bool {
	m.brkMu.Lock()
	defer m.brkMu.Unlock()
	b, ok := m.brk[name]
	if !ok || b.openUntil.IsZero() {
		return true
	}
	if time.Now().After(b.openUntil) {
		// 冷却结束：半开状态，允许一次试探
		b.fails = 0
		b.openUntil = time.Time{}
		metrics.Default.Set("llm_provider_available", metrics.Labels{"provider": name}, 1)
		return true
	}
	return false
}

// mark 记录一次调用结果，维护熔断状态。
func (m *Manager) mark(name string, ok bool) {
	m.brkMu.Lock()
	if m.brk == nil { // 允许测试直接构造 Manager（不经 NewManager）
		m.brk = make(map[string]*breaker, 4)
	}
	b, exists := m.brk[name]
	if !exists {
		b = &breaker{}
		m.brk[name] = b
	}
	if ok {
		b.fails = 0
		b.openUntil = time.Time{}
		metrics.Default.Set("llm_provider_available", metrics.Labels{"provider": name}, 1)
		m.brkMu.Unlock()
		return
	}
	b.fails++
	if b.fails >= breakerThreshold {
		b.openUntil = time.Now().Add(breakerCooldown)
		b.fails = 0
		metrics.Default.Inc("llm_provider_breaker_open_total", metrics.Labels{"provider": name})
		metrics.Default.Set("llm_provider_available", metrics.Labels{"provider": name}, 0)
		log.Warn("[llm] 数据源连续失败，熔断冷却", "provider", name, "cooldown", breakerCooldown.String())
	}
	m.brkMu.Unlock()
}

// looksUnsupportedOption 判断错误是否为「不支持 response_format / max_tokens」类参数错误。
// 只有这类错误才值得降级重试，网络错误/鉴权错误重试也一样失败。
func looksUnsupportedOption(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "response_format") && !strings.Contains(msg, "json_object") {
		return false
	}
	return strings.Contains(msg, "400") || strings.Contains(msg, "invalid") ||
		strings.Contains(msg, "unsupported") || strings.Contains(msg, "not support")
}

// Model 当前生效模型名（管理接口与状态展示用）
func (m *Manager) Model() string {
	cands := m.candidates(SceneGeneral)
	if len(cands) > 0 {
		return cands[0].Model()
	}
	return m.fallback.Model()
}

// chat 场景化对话（不带生成参数）。
// 直接复用 chatWithOpt 的候选链路：以前这里有一套与 chatWithOptOnce 几乎一样的
// 副本循环，两套逻辑各写一遍不仅容易走偏，埋点/记账也极易漏掉一边。
func (m *Manager) chat(ctx context.Context, scene, system, user string, temperature float64) (string, error) {
	return m.chatWithOpt(ctx, scene, system, user, temperature, CallOptions{})
}

func sceneOr(scene string) string {
	if strings.TrimSpace(scene) == "" {
		return SceneGeneral
	}
	return scene
}

// candidates 解析可用数据源顺序：场景命中 → 默认 → 优先级
func (m *Manager) candidates(scene string) []Provider {
	list := m.snapshot(context.Background())
	enabled := make([]Provider, 0, len(list))
	for _, p := range list {
		if p.Enabled && p.Model() != "" && strings.TrimSpace(p.BaseURL) != "" {
			enabled = append(enabled, p)
		}
	}
	sort.SliceStable(enabled, func(i, j int) bool {
		if enabled[i].IsDefault != enabled[j].IsDefault {
			return enabled[i].IsDefault
		}
		if enabled[i].Priority != enabled[j].Priority {
			return enabled[i].Priority > enabled[j].Priority
		}
		return enabled[i].Name < enabled[j].Name
	})
	if scene == "" {
		return enabled
	}
	out := make([]Provider, 0, len(enabled))
	for _, p := range enabled {
		if p.ServesScene(scene) {
			out = append(out, p)
		}
	}
	return append(out, filterScene(enabled, scene)...)
}

// filterScene 把不服务该场景的数据源也追加在后面，做最终兜底
func filterScene(list []Provider, scene string) []Provider {
	out := make([]Provider, 0, len(list))
	for _, p := range list {
		if !p.ServesScene(scene) {
			out = append(out, p)
		}
	}
	return out
}

func (m *Manager) clientFor(p Provider) *Client {
	timeout := time.Duration(p.TimeoutSec) * time.Second
	return NewTarget(Target{
		BaseURL:     p.BaseURL,
		APIKey:      p.APIKey,
		Model:       p.Model(),
		Temperature: p.Temperature,
		MaxTokens:   p.MaxTokens,
		Timeout:     timeout,
	})
}

// snapshot 带 TTL 的数据源快照；存储异常时返回空列表，由 fallback 兜底
func (m *Manager) snapshot(ctx context.Context) []Provider {
	m.mu.RLock()
	if m.loaded && time.Since(m.cachedAt) < m.ttl {
		out := m.cache
		m.mu.RUnlock()
		return out
	}
	m.mu.RUnlock()

	if m.repo == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	list, err := m.repo.List(ctx)
	if err != nil {
		log.Warn("[llm] 读取数据源失败，沿用上次快照", "err", err)
		m.mu.RLock()
		defer m.mu.RUnlock()
		return m.cache
	}
	m.mu.Lock()
	m.cache, m.cachedAt, m.loaded = list, time.Now(), true
	m.mu.Unlock()
	return list
}

// Invalidate 丢弃快照（配置变更后立即生效）
func (m *Manager) Invalidate() {
	m.mu.Lock()
	m.loaded = false
	m.cache = nil
	m.mu.Unlock()
}

// —— 数据源管理 ——

// —— 调用历史查询 ——

// —— 构造与校验 ——
