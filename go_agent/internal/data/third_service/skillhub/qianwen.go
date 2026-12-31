package skillhub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go_agent/internal/biz/skill"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// qwGatewayURL 千问市场网关；var 以便测试时替换为 httptest 服务
var qwGatewayURL = "https://cli.qianwenai.com/data/v2/api.json"

// 千问网关固定参数（见官方 qianwen-cli skillshub 插件的请求协议）
const (
	qwProduct = "WebsitePortal"
	qwRegion  = "cn-beijing"
	qwLang    = "zh-CN"
)

// isQianwenHub 主机是 qianwenai.com（含子域）即千问市场
func isQianwenHub(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Host)
	return host == "qianwenai.com" || strings.HasSuffix(host, ".qianwenai.com")
}

// qwCall 调一次千问市场网关，返回业务数据（data.data）。
// 网关两层信封：外层 {code:"200",data:{…}}，内层 {Message,Code?,Success?,Data?}；
// 内层 Success=false（如 NOT_FOUND）视为业务失败。
func (c *Client) qwCall(ctx context.Context, hub skill.Hub, action string, params map[string]string) (json.RawMessage, error) {
	if params == nil {
		params = map[string]string{}
	}
	body, _ := json.Marshal(struct {
		Product string            `json:"product"`
		Action  string            `json:"action"`
		Region  string            `json:"region"`
		Params  map[string]string `json:"params"`
	}{qwProduct, action, qwRegion, params})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, qwGatewayURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "go-agent-skillhub/1.0")
	if token := strings.TrimSpace(hub.Token); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("访问技能市场失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxPackageSize))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("技能市场返回 %d: %s", resp.StatusCode, truncate(raw, 300))
	}
	var outer struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	ct := resp.Header.Get("Content-Type")
	if err := json.Unmarshal(raw, &outer); err != nil {
		return nil, fmt.Errorf("%w: 网关响应无法解析（%s）", skill.ErrHubResponse, describeBody(ct, raw))
	}
	if outer.Code != "" && outer.Code != "200" {
		return nil, fmt.Errorf("%w: 网关错误 code=%s %s",
			skill.ErrHubResponse, outer.Code, truncateStr(strings.TrimSpace(outer.Message), 160))
	}
	var inner struct {
		Success *bool           `json:"Success"`
		Code    string          `json:"Code"`
		Message string          `json:"Message"`
		Data    json.RawMessage `json:"Data"`
	}
	if err := json.Unmarshal(outer.Data, &inner); err != nil {
		return nil, fmt.Errorf("%w: 市场响应无法解析（%s）", skill.ErrHubResponse, describeBody(ct, raw))
	}
	if (inner.Success != nil && !*inner.Success) || strings.EqualFold(inner.Code, "NOT_FOUND") {
		return nil, fmt.Errorf("%w: %s", skill.ErrHubResponse, truncateStr(strings.TrimSpace(inner.Message), 160))
	}
	if len(inner.Data) == 0 {
		return nil, fmt.Errorf("%w: 市场响应缺少 data.data", skill.ErrHubResponse)
	}
	return inner.Data, nil
}

// qwItemDTO SearchHub 列表条目
type qwItemDTO struct {
	ResourceName   string `json:"ResourceName"`
	CurrentVersion string `json:"CurrentVersion"`
	DisplayName    string `json:"DisplayName"`
	Description    string `json:"Description"`
	Channel        string `json:"Channel"`
	Tag            string `json:"Tag"`
	HeatValue      int    `json:"HeatValue"`
	Provider       struct {
		ProviderId   string `json:"ProviderId"`
		ProviderName string `json:"ProviderName"`
	} `json:"Provider"`
}

// qwSearch 走 SearchHub 动作。name 用裸 slug（安装接口要求合法 slug，
// 且 GetHubSkill/GetHubSkillDownload 裸名即可定位）；同名多 provider 时
// 网关按热度返回最优匹配。若传入 "@provider/slug" 形态，qwFetch 会自动拆分。
func (c *Client) qwSearch(ctx context.Context, hub skill.Hub, keyword string, limit int) ([]skill.HubSkill, error) {
	if limit > 50 {
		limit = 50
	}
	data, err := c.qwCall(ctx, hub, "SearchHub", map[string]string{
		"Query":         strings.TrimSpace(keyword),
		"ResourceTypes": `["skill"]`,
		"PageNo":        "1",
		"PageSize":      fmt.Sprint(limit),
	})
	if err != nil {
		return nil, err
	}
	var list struct {
		TotalCount int         `json:"TotalCount"`
		Items      []qwItemDTO `json:"Items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("%w: 搜索结果无法解析: %v", skill.ErrHubResponse, err)
	}
	out := make([]skill.HubSkill, 0, len(list.Items))
	seen := make(map[string]struct{}, len(list.Items))
	for _, d := range list.Items {
		name := strings.TrimSpace(d.ResourceName)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		var tags []string
		if t := strings.TrimSpace(d.Tag); t != "" {
			tags = []string{t}
		}
		out = append(out, skill.HubSkill{
			Name:        name,
			Version:     strings.TrimSpace(d.CurrentVersion),
			Title:       firstNonEmpty(d.DisplayName, d.ResourceName),
			Description: strings.TrimSpace(d.Description),
			Category:    strings.ToLower(strings.TrimSpace(d.Channel)),
			Tags:        tags,
			Downloads:   d.HeatValue,
		})
	}
	return out, nil
}

// splitQWName 拆 "@provider/slug"：返回 (provider, slug)；无前缀时 provider 为空。
func splitQWName(name string) (provider, slug string) {
	n := strings.TrimSpace(name)
	if i := strings.LastIndex(n, "/"); i > 0 {
		return n[:i], n[i+1:]
	}
	return "", n
}

// qwFetch 走 GetHubSkillDownload 拿签名 OSS 直链下载 zip，
// 再用 GetHubSkill 详情补齐标题/描述/标签（失败不影响安装）。
func (c *Client) qwFetch(ctx context.Context, hub skill.Hub, name, version string) (*skill.Skill, error) {
	provider, slug := splitQWName(name)
	if slug == "" {
		return nil, fmt.Errorf("%w: 技能名为空", skill.ErrInvalidURL)
	}
	params := map[string]string{"SkillName": slug}
	if provider != "" {
		params["Provider"] = provider
	}
	if v := strings.TrimSpace(version); v != "" && v != "latest" {
		params["SkillVersion"] = v
	}
	data, err := c.qwCall(ctx, hub, "GetHubSkillDownload", params)
	if err != nil {
		return nil, err
	}
	var dl struct {
		OssUrl string `json:"OssUrl"`
	}
	if err := json.Unmarshal(data, &dl); err != nil || strings.TrimSpace(dl.OssUrl) == "" {
		return nil, fmt.Errorf("%w: 下载接口未返回直链（%s）", skill.ErrHubResponse, truncate(data, 200))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dl.OssUrl, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", skill.ErrInvalidURL, err)
	}
	req.Header.Set("User-Agent", "go-agent-skillhub/1.0")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载技能包失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxPackageSize))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载技能包失败：OSS 返回 %d", resp.StatusCode)
	}
	if !isZip(raw) {
		return nil, fmt.Errorf("%w: 技能包不是 zip（%s）", skill.ErrHubResponse, describeBody(resp.Header.Get("Content-Type"), raw))
	}
	s, err := parseZip(raw)
	if err != nil {
		return nil, err
	}

	// 详情补元数据：zip 里不一定有完整 manifest
	if detail, derr := c.qwDetail(ctx, hub, provider, slug); derr == nil && detail != nil {
		if s.Title == "" {
			s.Title = detail.Title
		}
		if s.Description == "" {
			s.Description = detail.Description
		}
		if s.Category == "" {
			s.Category = detail.Category
		}
		if len(s.Tags) == 0 {
			s.Tags = detail.Tags
		}
		if s.Version == "" {
			s.Version = detail.Version
		}
	}
	// 安装标识以市场搜索返回的 name（"@provider/slug"）为准，
	// zip 里的顶层目录名不能覆盖它
	s.Name = name
	if s.Version == "" {
		s.Version = strings.TrimSpace(version)
	}
	return s, nil
}

// qwDetail 取技能详情（失败不影响安装）
func (c *Client) qwDetail(ctx context.Context, hub skill.Hub, provider, slug string) (*skill.Skill, error) {
	params := map[string]string{"SkillName": slug, "Language": qwLang}
	if provider != "" {
		params["Provider"] = provider
	}
	data, err := c.qwCall(ctx, hub, "GetHubSkill", params)
	if err != nil {
		return nil, err
	}
	var dto struct {
		DisplayName string `json:"DisplayName"`
		Description string `json:"Description"`
		Channel     string `json:"Channel"`
		Versions    []struct {
			Version  string `json:"Version"`
			IsLatest bool   `json:"IsLatest"`
		} `json:"Versions"`
		Tags []struct {
			TagName string `json:"TagName"`
		} `json:"Tags"`
	}
	if err := json.Unmarshal(data, &dto); err != nil {
		return nil, err
	}
	out := &skill.Skill{
		Title:       strings.TrimSpace(dto.DisplayName),
		Description: strings.TrimSpace(dto.Description),
		Category:    strings.ToLower(strings.TrimSpace(dto.Channel)),
	}
	for _, v := range dto.Versions {
		if v.IsLatest || out.Version == "" {
			out.Version = strings.TrimSpace(v.Version)
		}
		if v.IsLatest {
			break
		}
	}
	for _, t := range dto.Tags {
		if n := strings.TrimSpace(t.TagName); n != "" {
			out.Tags = append(out.Tags, n)
		}
	}
	return out, nil
}
