package skillhub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go_agent/internal/biz/skill"
	"io"
	"net/http"
	"strings"
)

// parseSkillHubList 解析 {code,data:{skills,total}} 形态的列表
func parseSkillHubList(raw []byte) ([]skill.HubSkill, error) {
	var resp struct {
		Code    *int   `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Total  int          `json:"total"`
			Skills []shSkillDTO `json:"skills"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	if resp.Code != nil && *resp.Code != 0 {
		return nil, fmt.Errorf("市场返回错误 code=%d %s", *resp.Code, strings.TrimSpace(resp.Message))
	}
	// 无结果时 skills 为 []；连 data 字段都没有说明接口形态不对
	if resp.Data.Skills == nil && resp.Data.Total == 0 {
		var probe map[string]any
		if json.Unmarshal(raw, &probe) == nil {
			if _, ok := probe["data"]; !ok {
				return nil, fmt.Errorf("响应缺少 data.skills 字段")
			}
		}
	}
	out := make([]skill.HubSkill, 0, len(resp.Data.Skills))
	seen := make(map[string]struct{}, len(resp.Data.Skills))
	for _, d := range resp.Data.Skills {
		name := strings.TrimSpace(d.Slug)
		if name == "" {
			name = strings.TrimSpace(d.Namespace.PublicSlug)
		}
		if name == "" {
			continue // 没有可安装标识的条目直接跳过
		}
		// 不同命名空间可能有同名 slug，而安装只按 slug 定位，保留首个避免重复展示
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, skill.HubSkill{
			Name:        name,
			Version:     strings.TrimSpace(d.Version),
			Title:       firstNonEmpty(d.Name, name),
			Description: firstNonEmpty(d.DescriptionZh, d.Description),
			Category:    strings.ToLower(strings.TrimSpace(d.Category)),
			Tags:        d.subCategoryNames(),
			Downloads:   d.Downloads,
		})
	}
	return out, nil
}

// decodeSkillList 依次尝试 {"skills":[…]}、{"data":{"skills":[…]}}、
// {"data":[…]}、{"items":[…]}、[…]，任一命中即返回。
func decodeSkillList(raw []byte) ([]hubSkillDTO, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	if trimmed[0] == '[' {
		var arr []hubSkillDTO
		if json.Unmarshal(trimmed, &arr) == nil {
			return arr, true
		}
		return nil, false
	}
	var obj struct {
		Skills []hubSkillDTO   `json:"skills"`
		Items  []hubSkillDTO   `json:"items"`
		Data   json.RawMessage `json:"data"`
	}
	if json.Unmarshal(trimmed, &obj) != nil {
		return nil, false
	}
	if obj.Skills != nil {
		return obj.Skills, true
	}
	if obj.Items != nil {
		return obj.Items, true
	}
	if len(obj.Data) > 0 {
		var inner struct {
			Skills []hubSkillDTO `json:"skills"`
			Items  []hubSkillDTO `json:"items"`
		}
		if json.Unmarshal(obj.Data, &inner) == nil {
			if inner.Skills != nil {
				return inner.Skills, true
			}
			if inner.Items != nil {
				return inner.Items, true
			}
		}
		var arr []hubSkillDTO
		if json.Unmarshal(obj.Data, &arr) == nil && arr != nil {
			return arr, true
		}
	}
	return nil, false
}

type shCat struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

// shSkillDTO SkillHub v0 列表条目
type shSkillDTO struct {
	Slug          string  `json:"slug"`
	Name          string  `json:"name"`
	Version       string  `json:"version"`
	Description   string  `json:"description"`
	DescriptionZh string  `json:"description_zh"`
	Category      string  `json:"category"`
	Downloads     int     `json:"downloads"`
	Installs      int     `json:"installs"`
	Stars         int     `json:"stars"`
	SubCategories []shCat `json:"subCategories"`
	Namespace     struct {
		CanonicalName string `json:"canonicalName"`
		Handle        string `json:"handle"`
		PublicSlug    string `json:"publicSlug"`
	} `json:"namespace"`
}

func (d shSkillDTO) subCategoryNames() []string {
	if len(d.SubCategories) == 0 {
		return nil
	}
	out := make([]string, 0, len(d.SubCategories))
	for _, c := range d.SubCategories {
		if n := strings.TrimSpace(c.Name); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// hubSkillDTO 通用 registry 列表条目（字段名兼容多种写法）
type hubSkillDTO struct {
	Name        string   `json:"name"`
	SkillName   string   `json:"skill_name"`
	Slug        string   `json:"slug"`
	DisplayName string   `json:"display_name"`
	Version     string   `json:"version"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Category    string   `json:"category"`
	Tags        []string `json:"tags"`
	Downloads   int      `json:"downloads"`
}

type packageDTO struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Category    string `json:"category"`
	Tags        []string
	Content     string `json:"content"`
	Files       []struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	} `json:"files"`
	// 兼容 {skill: {...}} 包装
	Skill *packageDTO `json:"skill"`
}

func parseJSON(raw []byte) (*skill.Skill, error) {
	var dto packageDTO
	if err := json.Unmarshal(raw, &dto); err != nil {
		return nil, fmt.Errorf("%w: 技能包 JSON 无法解析: %v", skill.ErrHubResponse, err)
	}
	if dto.Skill != nil {
		dto = *dto.Skill
	}
	s := &skill.Skill{
		Name:        strings.TrimSpace(dto.Name),
		Version:     strings.TrimSpace(dto.Version),
		Title:       strings.TrimSpace(dto.Title),
		Description: strings.TrimSpace(dto.Description),
		Category:    strings.ToLower(strings.TrimSpace(dto.Category)),
		Tags:        dto.Tags,
		Content:     dto.Content,
	}
	for _, f := range dto.Files {
		// 市场返回的文件路径同样要校验：`../` 会把文件写到技能目录之外
		name, ok := safeSkillPath(f.Path)
		if !ok {
			return nil, fmt.Errorf("%w: 技能包内含非法路径 %q", skill.ErrHubResponse, f.Path)
		}
		s.Files = append(s.Files, skill.File{Path: name, Content: f.Content, Size: len(f.Content)})
	}
	if s.Content == "" {
		for _, f := range s.Files {
			if strings.EqualFold(f.Path, "SKILL.md") {
				s.Content = f.Content
			}
		}
	}
	if s.Content == "" && len(s.Files) == 0 {
		return nil, fmt.Errorf("%w: 技能包为空", skill.ErrHubResponse)
	}
	return s, nil
}

func (c *Client) getWithType(ctx context.Context, hub skill.Hub, endpoint string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/json, application/zip")
	req.Header.Set("User-Agent", "go-agent-skillhub/1.0")
	if token := strings.TrimSpace(hub.Token); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("访问技能市场失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxPackageSize))
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("技能市场返回 %d（%s）: %s",
			resp.StatusCode, truncateStr(endpoint, 120), truncate(raw, 300))
	}
	return raw, resp.Header.Get("Content-Type"), nil
}

// describeBody 把响应特征压缩成一句可读的诊断信息（用于「无法解析」类报错）
func describeBody(contentType string, raw []byte) string {
	kind := "内容为空"
	if len(raw) > 0 {
		trimmed := bytes.TrimSpace(raw)
		switch {
		case isZip(trimmed):
			kind = "返回的是 zip 包"
		case len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '['):
			kind = "返回 JSON 但字段不匹配"
		case bytes.HasPrefix(bytes.ToLower(trimmed), []byte("<!doctype")) ||
			bytes.HasPrefix(bytes.ToLower(trimmed), []byte("<html")):
			kind = "返回 HTML 页面（该地址可能是网页而不是 API，可尝试 api.skillhub.cn）"
		default:
			kind = "返回内容不是 JSON"
		}
	}
	if ct := strings.TrimSpace(contentType); ct != "" {
		return kind + "；Content-Type=" + ct
	}
	return kind
}

func truncate(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
