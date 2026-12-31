// Package skillhub 技能市场（skillhub）HTTP 客户端。
//
// 支持两类市场，按 base_url 自动识别：
//
// 1) SkillHub（skillhub.cn）——国内技能市场，站点是 SPA，真正的接口在 api.skillhub.cn：
//
//	GET {api}/api/skills?page=1&pageSize=<n>&keyword=<kw>
//	     → {"code":0,"data":{"skills":[{slug,name,version,description,description_zh,
//	        category,downloads,installs,subCategories,namespace}],"total":N}}
//	GET {api}/api/v1/skills/{slug}
//	     → {"skill":{displayName,summary,summary_zh,category,subCategories},
//	        "latestVersion":{version}}
//	GET {api}/api/v1/download?slug={slug}[&version=<v>]
//	     → 302 → application/zip 技能包
//
//	把 https://www.skillhub.cn 这类页面地址填进 skill_hubs 也能用：会自动换成 api 主机。
//
// 2) 通用 registry（OpenAI 风格，base_url 由 skill_hubs 表决定）：
//
//		GET  {base}/api/v1/skills?q=<keyword>&limit=<n>
//		     → {"skills":[{name,version,title,description,category,tags,downloads}]}
//		       或直接返回数组、或 {"data":{"skills":[…]}}
//		GET  {base}/api/v1/skills/{name}                                （最新版）
//		GET  {base}/api/v1/skills/{name}/versions/{version}/download     （指定版本）
//		     → application/zip 技能包，或 JSON：
//		       {name,version,title,description,category,tags,content,
//		        files:[{path,content}]}
//
//	 3. 千问技能市场（qianwenai.com）——不是 REST registry，网页数据走阿里云
//	    data API 网关（协议参考官方 qianwen-cli 的 skillshub 插件，匿名可搜可装）：
//
//	    POST https://cli.qianwenai.com/data/v2/api.json
//	    {"product":"WebsitePortal","action":"SearchHub","region":"cn-beijing",
//	    "params":{"Query":kw,"ResourceTypes":"[\"skill\"]","PageNo":"1","PageSize":"n"}}
//	    → {"code":"200","data":{Message,Data:{TotalCount,Items:[…]}}}
//	    POST action=GetHubSkill         params={SkillName,Provider?,Language}
//	    → data.Data={DisplayName,Description,Versions:[{Version,IsLatest}],Tags:[…]}
//	    POST action=GetHubSkillDownload params={SkillName,Provider?,SkillVersion?}
//	    → data.Data={OssUrl} → GET 即 zip 技能包
//
//	    base_url 填网页地址（https://www.qianwenai.com/hub/skills）也能识别：
//	    主机是 *.qianwenai.com 即走本适配器。
//
// 鉴权：hub 配置了 token 时带 Authorization: Bearer <token>。
package skillhub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"go_agent/internal/biz/skill"
	"go_agent/internal/conf"
	"go_agent/internal/pkg/egress"
)

const (
	maxPackageSize = 20 << 20 // 技能包（下载后 zip 字节）上限 20MB
	maxSnippetLen  = 200      // 报错时附带的响应片段长度

	// 解压侧限额：20MB 的 zip 能解出上百 GB（zip 炸弹），
	// 所以「压缩包多大」和「解出多少」必须分开限。
	maxZipEntries   = 512      // 单包文件数上限
	maxZipEntrySize = 2 << 20  // 单个文本文件上限 2MB（技能正文没这么大）
	maxZipTotalSize = 32 << 20 // 解压后总字节上限
	maxZipRatio     = 200      // 单文件解压比上限（超过按炸弹处理）
)

// Client 实现 skill.HubClient
type Client struct {
	http *http.Client
}

var _ skill.HubClient = (*Client)(nil)

// New 创建技能市场客户端；超时取 data.skill.httpTimeout
//
// 出站校验：市场地址与技能包 URL 都来自管理面配置（skill_hubs 表 / 安装表单），
// 与 MCP endpoint 属于同一类 SSRF 入口，因此共用 pkg/egress 的 Dial 闸门。
func New(c *conf.Data) *Client {
	timeout := 30 * time.Second
	if t := c.GetSkill().GetHttpTimeout().AsDuration(); t > 0 {
		timeout = t
	}
	return &Client{http: egress.Client(timeout, egress.Options{})}
}

// —— 地址归一化 ——

// normalizeBase 去掉末尾 / 与 /api、/api/v1 后缀；SkillHub 的页面主机会替换成 api 主机。
// 返回的 bool 表示是否识别为 SkillHub 市场。
func normalizeBase(baseURL string) (string, bool) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", false
	}
	for _, suffix := range []string{"/api/v1", "/api"} {
		if strings.HasSuffix(base, suffix) {
			base = strings.TrimSuffix(base, suffix)
			break
		}
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return base, false
	}
	host := strings.ToLower(u.Host)
	if host == "skillhub.cn" || host == "www.skillhub.cn" || host == "api.skillhub.cn" {
		return "https://api.skillhub.cn", true
	}
	// 自建/镜像市场沿用原地址
	return base, false
}

// —— 搜索 ——

// Search 搜索技能市场
func (c *Client) Search(ctx context.Context, hub skill.Hub, keyword string, limit int) ([]skill.HubSkill, error) {
	if limit <= 0 {
		limit = 20
	}
	base, isHub := normalizeBase(hub.BaseURL)
	if base == "" {
		return nil, fmt.Errorf("%w: 市场地址为空", skill.ErrHubResponse)
	}
	if isQianwenHub(hub.BaseURL) {
		return c.qwSearch(ctx, hub, keyword, limit)
	}
	if isHub {
		return c.skillHubSearch(ctx, hub, base, keyword, limit)
	}
	return c.genericSearch(ctx, hub, base, keyword, limit)
}

// skillHubSearch 走 SkillHub 的 v0 列表接口（支持 keyword 过滤）
func (c *Client) skillHubSearch(ctx context.Context, hub skill.Hub, base, keyword string, limit int) ([]skill.HubSkill, error) {
	if limit > 100 {
		limit = 100 // 接口单页上限
	}
	q := url.Values{}
	q.Set("page", "1")
	q.Set("pageSize", fmt.Sprint(limit))
	if kw := strings.TrimSpace(keyword); kw != "" {
		q.Set("keyword", kw)
	}
	endpoint := base + "/api/skills?" + q.Encode()

	raw, contentType, err := c.getWithType(ctx, hub, endpoint)
	if err != nil {
		return nil, err
	}
	out, err := parseSkillHubList(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: 搜索结果无法解析（%s，%v）", skill.ErrHubResponse, describeBody(contentType, raw), err)
	}
	return out, nil
}

// genericSearch 兼容多种 registry 返回形态
func (c *Client) genericSearch(ctx context.Context, hub skill.Hub, base, keyword string, limit int) ([]skill.HubSkill, error) {
	endpoint := fmt.Sprintf("%s/api/v1/skills?q=%s&limit=%d", base,
		url.QueryEscape(strings.TrimSpace(keyword)), limit)
	raw, contentType, err := c.getWithType(ctx, hub, endpoint)
	if err != nil {
		return nil, err
	}
	list, ok := decodeSkillList(raw)
	if !ok {
		return nil, fmt.Errorf("%w: 搜索结果无法解析（%s）；请确认市场地址指向 API 而不是网页",
			skill.ErrHubResponse, describeBody(contentType, raw))
	}
	out := make([]skill.HubSkill, 0, len(list))
	for _, d := range list {
		name := firstNonEmpty(d.Name, d.SkillName, d.Slug)
		if strings.TrimSpace(name) == "" {
			continue
		}
		out = append(out, skill.HubSkill{
			Name:        strings.TrimSpace(name),
			Version:     strings.TrimSpace(d.Version),
			Title:       firstNonEmpty(d.Title, d.DisplayName, d.Name, d.Slug),
			Description: strings.TrimSpace(d.Description),
			Category:    strings.ToLower(strings.TrimSpace(d.Category)),
			Tags:        d.Tags,
			Downloads:   d.Downloads,
		})
	}
	return out, nil
}

// FetchURL 直接从 URL 拉技能包。
//
// 支持的形态（按内容自动识别，不看后缀）：
//   - zip：包内 SKILL.md + 其它文本文件，顶层目录会自动去掉；
//   - JSON：{name,version,title,description,content,files:[{path,content}]}（可包一层 skill）；
//   - 纯文本 / Markdown：当作 SKILL.md 正文，名称由调用方指定。
//
// 私有链接可传 token（Authorization: Bearer）；返回 HTML 页面时直接报错，
// 避免把控制台页面当成技能装进去。
func (c *Client) FetchURL(ctx context.Context, rawURL, token string) (*skill.Skill, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", skill.ErrInvalidURL, err)
	}
	req.Header.Set("Accept", "application/json, application/zip, text/markdown, text/plain")
	req.Header.Set("User-Agent", "go-agent-skillhub/1.0")
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载技能包失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxPackageSize))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载技能包返回 %d（%s）: %s",
			resp.StatusCode, truncateStr(rawURL, 120), truncate(raw, 300))
	}
	if isZip(raw) {
		return parseZip(raw)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && (trimmed[0] == '{') {
		if s, jerr := parseJSON(raw); jerr == nil {
			return s, nil
		}
		// JSON 解析失败时继续按文本处理：有些 SKILL.md 本身以 { 开头（例如含 JSON 示例）
	}
	if !utf8.Valid(trimmed) || bytes.IndexByte(trimmed, 0) >= 0 {
		return nil, fmt.Errorf("%w: 下载内容不是文本（可能是不支持的二进制包）", skill.ErrHubResponse)
	}
	if looksHTMLBody(trimmed) {
		return nil, fmt.Errorf("%w: 该地址返回的是 HTML 页面，不是技能包（检查链接是否指向下载地址）", skill.ErrHubResponse)
	}
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: 下载内容为空", skill.ErrHubResponse)
	}
	return &skill.Skill{Content: string(trimmed), Files: nil}, nil
}

// looksHTMLBody 判断响应体是否是一个网页（而非技能包）
func looksHTMLBody(raw []byte) bool {
	lower := bytes.ToLower(raw)
	return bytes.HasPrefix(lower, []byte("<!doctype")) || bytes.HasPrefix(lower, []byte("<html"))
}

// —— 下载 ——

// Fetch 拉取技能包
func (c *Client) Fetch(ctx context.Context, hub skill.Hub, name, version string) (*skill.Skill, error) {
	base, isHub := normalizeBase(hub.BaseURL)
	if base == "" {
		return nil, fmt.Errorf("%w: 市场地址为空", skill.ErrHubResponse)
	}
	if isQianwenHub(hub.BaseURL) {
		return c.qwFetch(ctx, hub, name, version)
	}
	if isHub {
		return c.skillHubFetch(ctx, hub, base, name, version)
	}
	return c.genericFetch(ctx, hub, base, name, version)
}

// skillHubFetch 下载 zip 包，并用详情接口补齐标题/描述/分类
func (c *Client) skillHubFetch(ctx context.Context, hub skill.Hub, base, name, version string) (*skill.Skill, error) {
	q := url.Values{}
	q.Set("slug", name)
	if v := strings.TrimSpace(version); v != "" && v != "latest" {
		q.Set("version", v)
	}
	raw, contentType, err := c.getWithType(ctx, hub, base+"/api/v1/download?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var s *skill.Skill
	if isZip(raw) {
		s, err = parseZip(raw)
		if err != nil {
			return nil, err
		}
	} else if js, jerr := parseJSON(raw); jerr == nil {
		// 少数镜像直接返回 JSON 包
		s = js
	} else {
		return nil, fmt.Errorf("%w: 下载技能包失败（%s）", skill.ErrHubResponse, describeBody(contentType, raw))
	}

	// 详情接口补元数据：列表接口没有 summary，zip 里也不一定有 manifest
	if detail, derr := c.skillHubDetail(ctx, hub, base, name); derr == nil && detail != nil {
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
	if s.Name == "" {
		s.Name = name
	}
	if s.Version == "" {
		s.Version = strings.TrimSpace(version)
	}
	return s, nil
}

// skillHubDetail 取技能详情（失败不影响安装）
func (c *Client) skillHubDetail(ctx context.Context, hub skill.Hub, base, name string) (*skill.Skill, error) {
	raw, _, err := c.getWithType(ctx, hub, base+"/api/v1/skills/"+url.PathEscape(name))
	if err != nil {
		return nil, err
	}
	var dto struct {
		LatestVersion struct {
			Version string `json:"version"`
		} `json:"latestVersion"`
		Skill struct {
			DisplayName   string  `json:"displayName"`
			Summary       string  `json:"summary"`
			SummaryZh     string  `json:"summary_zh"`
			Category      string  `json:"category"`
			SubCategories []shCat `json:"subCategories"`
		} `json:"skill"`
	}
	if err := json.Unmarshal(raw, &dto); err != nil {
		return nil, err
	}
	out := &skill.Skill{
		Title:       strings.TrimSpace(dto.Skill.DisplayName),
		Description: firstNonEmpty(dto.Skill.SummaryZh, dto.Skill.Summary),
		Category:    strings.ToLower(strings.TrimSpace(dto.Skill.Category)),
		Version:     strings.TrimSpace(dto.LatestVersion.Version),
	}
	for _, c := range dto.Skill.SubCategories {
		if n := strings.TrimSpace(c.Name); n != "" {
			out.Tags = append(out.Tags, n)
		}
	}
	return out, nil
}

// genericFetch 按通用 registry 约定拉包：优先指定版本的 download 端点，其次 latest 端点。
func (c *Client) genericFetch(ctx context.Context, hub skill.Hub, base, name, version string) (*skill.Skill, error) {
	escaped := url.PathEscape(name)
	var endpoint string
	if v := strings.TrimSpace(version); v != "" && v != "latest" {
		endpoint = fmt.Sprintf("%s/api/v1/skills/%s/versions/%s/download", base, escaped, url.PathEscape(v))
	} else {
		endpoint = fmt.Sprintf("%s/api/v1/skills/%s", base, escaped)
	}
	raw, contentType, err := c.getWithType(ctx, hub, endpoint)
	if err != nil {
		return nil, err
	}
	var s *skill.Skill
	if strings.Contains(contentType, "zip") || isZip(raw) {
		s, err = parseZip(raw)
	} else {
		s, err = parseJSON(raw)
	}
	if err != nil {
		return nil, err
	}
	if s.Name == "" {
		s.Name = name
	}
	if s.Version == "" {
		s.Version = strings.TrimSpace(version)
	}
	return s, nil
}

// —— 千问技能市场（qianwenai.com，阿里云 data API 网关）——

// —— DTO ——

// —— HTTP ——
