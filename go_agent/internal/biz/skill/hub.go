package skill

import (
	"context"
	"fmt"
	"go_agent/internal/pkg/egress"
	"strings"
)

// SearchHub 搜索技能市场；hubName 为空用默认市场
func (u *UseCase) SearchHub(ctx context.Context, keyword, hubName string, limit int) ([]HubSkill, error) {
	hub, err := u.resolveHub(ctx, hubName)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	list, err := u.hub.Search(ctx, *hub, strings.TrimSpace(keyword), limit)
	if err != nil {
		return nil, err
	}
	// 标记已安装，便于前端展示「已安装 / 可安装」
	installed := make(map[string]struct{})
	if all, lerr := u.repo.List(ctx, Filter{Limit: 10000}); lerr == nil {
		for _, s := range all {
			installed[s.Name] = struct{}{}
		}
	}
	for i := range list {
		if _, ok := installed[list[i].Name]; ok {
			list[i].Installed = true
		}
		list[i].Hub = hub.Name
	}
	// 保持市场返回的顺序（相关度/热度），不要按名字重排，否则搜索结果看起来是乱的
	return list, nil
}

// InstallFromHub 从技能市场下载并安装
func (u *UseCase) InstallFromHub(ctx context.Context, in InstallFromHubInput) (*Skill, error) {
	name := strings.TrimSpace(in.Name)
	if !validName(name) {
		return nil, ErrInvalidName
	}
	hub, err := u.resolveHub(ctx, in.Hub)
	if err != nil {
		return nil, err
	}
	pkg, err := u.hub.Fetch(ctx, *hub, name, strings.TrimSpace(in.Version))
	if err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, ErrHubResponse
	}
	pkg.Name = name
	if strings.TrimSpace(in.Version) != "" {
		pkg.Version = strings.TrimSpace(in.Version)
	}
	pkg.Source = SourceHub
	pkg.SourceURL = hub.BaseURL
	if in.Enable != nil {
		pkg.Enabled = *in.Enable
	} else {
		pkg.Enabled = true
	}
	normalized, err := u.build(ctx, name, InstallInput{
		Name:        name,
		Version:     pkg.Version,
		Title:       pkg.Title,
		Description: pkg.Description,
		Category:    pkg.Category,
		Tags:        pkg.Tags,
		Content:     pkg.Content,
		Files:       pkg.Files,
		Enabled:     &pkg.Enabled,
	})
	if err != nil {
		return nil, err
	}
	normalized.Source = SourceHub
	normalized.SourceURL = hub.BaseURL
	u.applyOwnership(ctx, normalized)
	if err := u.repo.Save(ctx, normalized); err != nil {
		return nil, err
	}
	if err := u.registerInstalled(ctx, normalized.Name); err != nil {
		return nil, err
	}
	if normalized.Enabled {
		if err := u.materialize(normalized); err != nil {
			return nil, err
		}
	}
	return u.repo.Get(ctx, name)
}

// ImportFromURL 从技能包 URL 安装。
//
// 覆盖「没有市场 API、只给一个下载链接」的分发方式（如千问技能包、内部 GitLab 归档）：
// zip 包按包内目录结构入库；单文件按 SKILL.md 正文处理（此时必须传 name）；
// JSON 包按 {name,version,content,files} 解析。私有链接可传 token（Bearer）。
func (u *UseCase) ImportFromURL(ctx context.Context, in ImportFromURLInput) (*Skill, error) {
	raw := strings.TrimSpace(in.URL)
	// 出站闸门：技能包地址同样是「服务端替你去下载」，只校验前缀就能被当成
	// 内网探测器（http://169.254.169.254/… 会被当技能包拉回来）。
	if err := egress.ValidateURL(raw); err != nil {
		return nil, fmt.Errorf("%w: %q", ErrInvalidURL, raw)
	}
	pkg, err := u.hub.FetchURL(ctx, raw, strings.TrimSpace(in.Token))
	if err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, ErrHubResponse
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = strings.TrimSpace(pkg.Name)
	}
	if name == "" {
		return nil, fmt.Errorf("%w: 该链接里没有技能名，请显式指定 name", ErrInvalidName)
	}
	if !validName(name) {
		return nil, ErrInvalidName
	}
	if v := strings.TrimSpace(in.Version); v != "" {
		pkg.Version = v
	}
	enabled := true
	if in.Enable != nil {
		enabled = *in.Enable
	}
	normalized, err := u.build(ctx, name, InstallInput{
		Name:        name,
		Version:     pkg.Version,
		Title:       pkg.Title,
		Description: pkg.Description,
		Category:    pkg.Category,
		Tags:        pkg.Tags,
		Content:     pkg.Content,
		Files:       pkg.Files,
		Enabled:     &enabled,
	})
	if err != nil {
		return nil, err
	}
	normalized.Source = SourceURL
	normalized.SourceURL = raw
	u.applyOwnership(ctx, normalized)
	if err := u.repo.Save(ctx, normalized); err != nil {
		return nil, err
	}
	if err := u.registerInstalled(ctx, normalized.Name); err != nil {
		return nil, err
	}
	if normalized.Enabled {
		if err := u.materialize(normalized); err != nil {
			return nil, err
		}
	}
	return u.repo.Get(ctx, name)
}

// ListHubs 技能市场列表（token 脱敏）
func (u *UseCase) ListHubs(ctx context.Context) ([]Hub, error) {
	list, err := u.repo.ListHubs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Hub, 0, len(list))
	for _, h := range list {
		out = append(out, h.Masked())
	}
	return out, nil
}

// CreateHub 新增技能市场
func (u *UseCase) CreateHub(ctx context.Context, in HubInput) (*Hub, error) {
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	h := &Hub{
		Name:        strings.TrimSpace(in.Name),
		BaseURL:     strings.TrimRight(strings.TrimSpace(in.BaseURL), "/"),
		Token:       strings.TrimSpace(in.Token),
		Enabled:     enabled,
		IsDefault:   in.IsDefault,
		Description: strings.TrimSpace(in.Description),
	}
	if err := validateHub(h); err != nil {
		return nil, err
	}
	if err := u.repo.SaveHub(ctx, h); err != nil {
		return nil, err
	}
	if h.IsDefault {
		if err := u.repo.SetDefaultHub(ctx, h.Name); err != nil {
			return nil, err
		}
	}
	out := h.Masked()
	return &out, nil
}

// UpdateHub 修改技能市场（token 传空表示保持原值）
func (u *UseCase) UpdateHub(ctx context.Context, name string, in HubPatch) (*Hub, error) {
	h, err := u.repo.GetHub(ctx, strings.TrimSpace(name))
	if err != nil {
		return nil, err
	}
	if in.BaseURL != nil {
		h.BaseURL = strings.TrimRight(strings.TrimSpace(*in.BaseURL), "/")
	}
	if in.Token != nil && strings.TrimSpace(*in.Token) != "" {
		h.Token = strings.TrimSpace(*in.Token)
	}
	if in.Enabled != nil {
		h.Enabled = *in.Enabled
	}
	if in.IsDefault != nil {
		h.IsDefault = *in.IsDefault
	}
	if in.Description != nil {
		h.Description = strings.TrimSpace(*in.Description)
	}
	if err := validateHub(h); err != nil {
		return nil, err
	}
	if err := u.repo.SaveHub(ctx, h); err != nil {
		return nil, err
	}
	if h.IsDefault {
		if err := u.repo.SetDefaultHub(ctx, h.Name); err != nil {
			return nil, err
		}
	}
	out := h.Masked()
	return &out, nil
}

// DeleteHub 删除技能市场
func (u *UseCase) DeleteHub(ctx context.Context, name string) error {
	return u.repo.DeleteHub(ctx, strings.TrimSpace(name))
}

// SetDefaultHub 切换默认技能市场
func (u *UseCase) SetDefaultHub(ctx context.Context, name string) (*Hub, error) {
	if err := u.repo.SetDefaultHub(ctx, strings.TrimSpace(name)); err != nil {
		return nil, err
	}
	h, err := u.repo.GetHub(ctx, strings.TrimSpace(name))
	if err != nil {
		return nil, err
	}
	out := h.Masked()
	return &out, nil
}

// resolveHub 解析市场：指定名 → 默认 → conf 兜底
func (u *UseCase) resolveHub(ctx context.Context, name string) (*Hub, error) {
	name = strings.TrimSpace(name)
	if name != "" {
		return u.repo.GetHub(ctx, name)
	}
	hubs, err := u.repo.ListHubs(ctx)
	if err == nil {
		for i := range hubs {
			if hubs[i].IsDefault && hubs[i].Enabled {
				return &hubs[i], nil
			}
		}
		for i := range hubs {
			if hubs[i].Enabled {
				return &hubs[i], nil
			}
		}
	}
	if u.confHub.BaseURL != "" {
		h := u.confHub
		return &h, nil
	}
	return nil, ErrNoHub
}

func validateHub(h *Hub) error {
	if !validName(h.Name) {
		return fmt.Errorf("%w: 市场名称需为小写字母数字开头，可含 . _ -", ErrInvalidName)
	}
	if err := egress.ValidateURL(h.BaseURL); err != nil {
		return fmt.Errorf("%w: base_url 不合法（%v）", ErrHubResponse, err)
	}
	return nil
}
