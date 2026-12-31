package llm

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// ListProviders 数据源列表（密钥脱敏）
func (m *Manager) ListProviders(ctx context.Context, includeDisabled bool) ([]Provider, error) {
	if m.repo == nil {
		return nil, nil
	}
	list, err := m.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Provider, 0, len(list))
	for _, p := range list {
		if !includeDisabled && !p.Enabled {
			continue
		}
		out = append(out, p.Masked())
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsDefault != out[j].IsDefault {
			return out[i].IsDefault
		}
		if out[i].Priority != out[j].Priority {
			return out[i].Priority > out[j].Priority
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// GetProvider 单个数据源（脱敏）
func (m *Manager) GetProvider(ctx context.Context, name string) (*Provider, error) {
	p, err := m.repo.Get(ctx, strings.TrimSpace(name))
	if err != nil {
		return nil, err
	}
	out := p.Masked()
	return &out, nil
}

// CreateProvider 新增数据源
func (m *Manager) CreateProvider(ctx context.Context, in CreateProviderInput) (*Provider, error) {
	p, err := buildProvider(in)
	if err != nil {
		return nil, err
	}
	if err := m.repo.Create(ctx, p); err != nil {
		return nil, err
	}
	if p.IsDefault {
		if err := m.repo.SetDefault(ctx, p.Name); err != nil {
			return nil, err
		}
	}
	m.Invalidate()
	out := p.Masked()
	return &out, nil
}

// UpdateProvider 修改数据源（api_key 传空表示保持不变）
func (m *Manager) UpdateProvider(ctx context.Context, name string, in UpdateProviderInput) (*Provider, error) {
	p, err := m.repo.Get(ctx, strings.TrimSpace(name))
	if err != nil {
		return nil, err
	}
	applyPatch(p, in)
	if err := validateProvider(p); err != nil {
		return nil, err
	}
	if err := m.repo.Update(ctx, p); err != nil {
		return nil, err
	}
	if in.IsDefault != nil && *in.IsDefault {
		if err := m.repo.SetDefault(ctx, p.Name); err != nil {
			return nil, err
		}
		p.IsDefault = true
	}
	m.Invalidate()
	out := p.Masked()
	return &out, nil
}

// DeleteProvider 删除数据源；默认源删除后自动把优先级最高的启用源设为默认
func (m *Manager) DeleteProvider(ctx context.Context, name string) error {
	p, err := m.repo.Get(ctx, name)
	if err != nil {
		return err
	}
	list, err := m.repo.List(ctx)
	if err != nil {
		return err
	}
	enabled := 0
	for _, it := range list {
		if it.Enabled {
			enabled++
		}
	}
	if p.Enabled && enabled <= 1 {
		return ErrLastProvider
	}
	if err := m.repo.Delete(ctx, name); err != nil {
		return err
	}
	if p.IsDefault {
		for _, it := range list {
			if it.Name != p.Name && it.Enabled {
				if err := m.repo.SetDefault(ctx, it.Name); err != nil {
					log.Error("[llm] 迁移默认数据源失败", "err", err)
				}
				break
			}
		}
	}
	m.Invalidate()
	return nil
}

// SetDefault 切换默认数据源
func (m *Manager) SetDefault(ctx context.Context, name string) (*Provider, error) {
	if err := m.repo.SetDefault(ctx, strings.TrimSpace(name)); err != nil {
		return nil, err
	}
	m.Invalidate()
	return m.GetProvider(ctx, name)
}

// SetEnabled 启用/停用数据源
func (m *Manager) SetEnabled(ctx context.Context, name string, enabled bool) (*Provider, error) {
	p, err := m.repo.Get(ctx, strings.TrimSpace(name))
	if err != nil {
		return nil, err
	}
	if !enabled && p.Enabled {
		list, lerr := m.repo.List(ctx)
		if lerr != nil {
			return nil, lerr
		}
		enabledCount := 0
		for _, it := range list {
			if it.Enabled {
				enabledCount++
			}
		}
		if enabledCount <= 1 {
			return nil, ErrLastProvider
		}
	}
	p.Enabled = enabled
	if err := m.repo.Update(ctx, p); err != nil {
		return nil, err
	}
	m.Invalidate()
	out := p.Masked()
	return &out, nil
}

// TestProvider 连通性测试：发一句最小对话，返回耗时与回复
func (m *Manager) TestProvider(ctx context.Context, name string) (*TestResult, error) {
	p, err := m.repo.Get(ctx, strings.TrimSpace(name))
	if err != nil {
		return nil, err
	}
	start := time.Now()
	reply, usage, err := m.clientFor(*p).ChatTempDetailed(ctx, "你是连通性测试助手，只回复 OK。", "ping", 0)
	m.record(ctx, p.Name, p.Model(), SceneGeneral, 0, "连通性测试", "ping", reply, usage, time.Since(start), err)
	res := &TestResult{
		Provider:  p.Name,
		Model:     p.Model(),
		LatencyMS: time.Since(start).Milliseconds(),
	}
	if err != nil {
		res.Error = err.Error()
		return res, nil
	}
	res.OK = true
	res.Reply = strings.TrimSpace(reply)
	return res, nil
}

// RemoteModels 拉取数据源可用模型列表（不落库，供前端选择）
func (m *Manager) RemoteModels(ctx context.Context, name string) ([]string, error) {
	p, err := m.repo.Get(ctx, strings.TrimSpace(name))
	if err != nil {
		return nil, err
	}
	return m.clientFor(*p).ListModels(ctx)
}

// Chat 管理端调试对话：provider 为空走场景路由
func (m *Manager) ChatWith(ctx context.Context, in ChatInput) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", fmt.Errorf("%w: user 不能为空", ErrInvalidProvider)
	}
	system := in.System
	if strings.TrimSpace(system) == "" {
		system = "你是一个乐于助人的助手。"
	}
	if strings.TrimSpace(in.Provider) != "" {
		p, err := m.repo.Get(ctx, strings.TrimSpace(in.Provider))
		if err != nil {
			return "", err
		}
		temp := p.Temperature
		if in.Temperature > 0 {
			temp = in.Temperature
		}
		start := time.Now()
		out, usage, err := m.clientFor(*p).ChatTempDetailed(ctx, system, user, temp)
		m.record(ctx, p.Name, p.Model(), in.Scene, temp, system, user, out, usage, time.Since(start), err)
		return out, err
	}
	if in.Temperature > 0 {
		return m.chat(ctx, in.Scene, system, user, in.Temperature)
	}
	return m.chat(ctx, in.Scene, system, user, -1)
}

// Stats 数据源规模
func (m *Manager) Stats(ctx context.Context) (Stats, error) {
	if m.repo == nil {
		return Stats{}, nil
	}
	return m.repo.Stats(ctx)
}

func buildProvider(in CreateProviderInput) (*Provider, error) {
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	p := &Provider{
		Name:         strings.TrimSpace(in.Name),
		Kind:         normalizeKind(in.Kind),
		BaseURL:      strings.TrimRight(strings.TrimSpace(in.BaseURL), "/"),
		APIKey:       strings.TrimSpace(in.APIKey),
		Models:       cleanStrings(in.Models),
		DefaultModel: strings.TrimSpace(in.DefaultModel),
		ImageModels:  cleanStrings(in.ImageModels),
		VideoModels:  cleanStrings(in.VideoModels),
		Temperature:  clampTemp(in.Temperature),
		MaxTokens:    in.MaxTokens,
		TimeoutSec:   in.TimeoutSec,
		Enabled:      enabled,
		IsDefault:    in.IsDefault,
		Priority:     in.Priority,
		Scenes:       cleanScenes(in.Scenes),
		Description:  strings.TrimSpace(in.Description),
	}
	if p.DefaultModel == "" && len(p.Models) > 0 {
		p.DefaultModel = p.Models[0]
	}
	if p.TimeoutSec <= 0 {
		p.TimeoutSec = 120
	}
	if p.Temperature == 0 {
		p.Temperature = 0.3
	}
	if err := validateProvider(p); err != nil {
		return nil, err
	}
	return p, nil
}

func applyPatch(p *Provider, in UpdateProviderInput) {
	if in.Kind != nil {
		p.Kind = normalizeKind(*in.Kind)
	}
	if in.BaseURL != nil {
		p.BaseURL = strings.TrimRight(strings.TrimSpace(*in.BaseURL), "/")
	}
	if in.APIKey != nil && strings.TrimSpace(*in.APIKey) != "" {
		p.APIKey = strings.TrimSpace(*in.APIKey)
	}
	if in.Models != nil {
		p.Models = cleanStrings(*in.Models)
	}
	if in.DefaultModel != nil {
		p.DefaultModel = strings.TrimSpace(*in.DefaultModel)
	}
	if in.ImageModels != nil {
		p.ImageModels = cleanStrings(*in.ImageModels)
	}
	if in.VideoModels != nil {
		p.VideoModels = cleanStrings(*in.VideoModels)
	}
	if in.Temperature != nil {
		p.Temperature = clampTemp(*in.Temperature)
	}
	if in.MaxTokens != nil {
		p.MaxTokens = *in.MaxTokens
	}
	if in.TimeoutSec != nil {
		p.TimeoutSec = *in.TimeoutSec
	}
	if in.Enabled != nil {
		p.Enabled = *in.Enabled
	}
	if in.IsDefault != nil {
		p.IsDefault = *in.IsDefault
	}
	if in.Priority != nil {
		p.Priority = *in.Priority
	}
	if in.Scenes != nil {
		p.Scenes = cleanScenes(*in.Scenes)
	}
	if in.Description != nil {
		p.Description = strings.TrimSpace(*in.Description)
	}
	if p.DefaultModel == "" && len(p.Models) > 0 {
		p.DefaultModel = p.Models[0]
	}
	if p.TimeoutSec <= 0 {
		p.TimeoutSec = 120
	}
}

func validateProvider(p *Provider) error {
	if !validName(p.Name) {
		return fmt.Errorf("%w: 名称需以字母数字开头，可含 . _ -，最长 64 字符", ErrInvalidProvider)
	}
	if !strings.HasPrefix(p.BaseURL, "http://") && !strings.HasPrefix(p.BaseURL, "https://") {
		return fmt.Errorf("%w: base_url 必须以 http:// 或 https:// 开头", ErrInvalidProvider)
	}
	if p.Model() == "" {
		return fmt.Errorf("%w: 需要配置 default_model 或 models", ErrInvalidProvider)
	}
	if p.TimeoutSec < 1 || p.TimeoutSec > 600 {
		return fmt.Errorf("%w: timeout_seconds 需在 1-600 之间", ErrInvalidProvider)
	}
	return nil
}

func validName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 && !ok {
			return false
		}
		if !ok && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func normalizeKind(k string) string {
	k = strings.ToLower(strings.TrimSpace(k))
	switch k {
	case "":
		return KindCustom
	case KindOpenAI, KindDeepSeek, KindOllama, KindQwen, KindSiliconFlow, KindMoonshot, KindCustom:
		return k
	default:
		return KindCustom
	}
}

func clampTemp(t float64) float64 {
	switch {
	case t < 0:
		return 0
	case t > 2:
		return 2
	default:
		return t
	}
}

func cleanStrings(list []string) []string {
	seen := make(map[string]struct{}, len(list))
	out := make([]string, 0, len(list))
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func cleanScenes(list []string) []string {
	out := cleanStrings(list)
	if len(out) == 0 {
		return []string{SceneGeneral}
	}
	return out
}

func nonEmpty(list []string) []string { return cleanStrings(list) }
