package skillhub

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"go_agent/internal/biz/skill"
	"io"
	"path"
	"strings"
	"unicode/utf8"
)

// archiveEntry zip 内的文本条目
type archiveEntry struct {
	name    string
	content string
}

// safeSkillPath 校验技能包内的相对路径。
//
// 技能文件最终会落到技能目录下的磁盘路径，`../`、绝对路径、盘符
// 都能把写入点搬到目录之外（覆盖 configs / 其他技能的文件）。
func safeSkillPath(name string) (string, bool) {
	n := strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if n == "" {
		return "", false
	}
	n = path.Clean(n)
	switch {
	case n == "." || n == "..", strings.HasPrefix(n, "../"), strings.HasPrefix(n, "/"):
		return "", false
	case len(n) > 1 && n[1] == ':': // Windows 盘符（C:/…）
		return "", false
	}
	return n, true
}

// safeZipEntry zip 条目限额：单文件解压后大小 + 压缩比。
//
// 声明大小不可全信（zip 头可以伪造），所以读的时候还有 io.LimitReader 兜底；
// 这里先按声明值拦掉明显的炸弹，避免白花 IO。
func safeZipEntry(f *zip.File) bool {
	if f.UncompressedSize64 > maxZipEntrySize {
		return false
	}
	if f.CompressedSize64 > 0 && f.UncompressedSize64 > 1<<20 {
		if f.UncompressedSize64/f.CompressedSize64 > maxZipRatio {
			return false
		}
	}
	return true
}

// parseZip 解析 zip 技能包：只收文本文件，跳过目录与二进制；
// 若全部条目共享同一个顶层目录则去掉该前缀。
func parseZip(raw []byte) (*skill.Skill, error) {
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("%w: zip 解析失败: %v", skill.ErrHubResponse, err)
	}
	type entry = archiveEntry
	var entries []entry
	total := int64(0)
	for _, f := range reader.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if isMetaFile(f.Name) {
			continue // _meta.json 之类是市场写入的元信息，不进技能目录
		}
		if !safeZipEntry(f) {
			return nil, fmt.Errorf("%w: 技能包内含可疑条目 %q（过大或压缩比异常）", skill.ErrHubResponse, f.Name)
		}
		if len(entries) >= maxZipEntries {
			return nil, fmt.Errorf("%w: 技能包文件数超过上限（%d）", skill.ErrHubResponse, maxZipEntries)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("%w: 读取 %s 失败", skill.ErrHubResponse, f.Name)
		}
		// 多读 1 字节用来判断"是否超限"：LimitReader 直接截断会把超限文件
		// 当成正常内容收下（内容残缺但看不出来）
		content, err := io.ReadAll(io.LimitReader(rc, maxZipEntrySize+1))
		_ = rc.Close()
		if err != nil {
			return nil, fmt.Errorf("%w: 读取 %s 失败", skill.ErrHubResponse, f.Name)
		}
		if len(content) > maxZipEntrySize {
			return nil, fmt.Errorf("%w: 文件 %s 超过单文件上限（%d 字节）", skill.ErrHubResponse, f.Name, maxZipEntrySize)
		}
		total += int64(len(content))
		if total > maxZipTotalSize {
			return nil, fmt.Errorf("%w: 技能包解压后超过上限（%d 字节）", skill.ErrHubResponse, maxZipTotalSize)
		}
		if !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
			continue // 二进制资源（图片/二进制脚本）暂不入库
		}
		entries = append(entries, entry{name: f.Name, content: string(content)})
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("%w: zip 内没有文本文件", skill.ErrHubResponse)
	}
	prefix := commonPrefix(entries)
	s := &skill.Skill{}
	if prefix != "" {
		s.Name = strings.TrimSuffix(prefix, "/")
	}
	for _, e := range entries {
		name := strings.TrimPrefix(e.name, prefix)
		if name == "" {
			continue
		}
		name, ok := safeSkillPath(name)
		if !ok {
			return nil, fmt.Errorf("%w: 技能包内含非法路径 %q", skill.ErrHubResponse, e.name)
		}
		if strings.EqualFold(name, "SKILL.md") {
			s.Content = e.content
			continue // 正文单独存 content，避免与文件表重复
		}
		if strings.EqualFold(name, "manifest.json") {
			var meta struct {
				Name        string   `json:"name"`
				Version     string   `json:"version"`
				Title       string   `json:"title"`
				Description string   `json:"description"`
				Category    string   `json:"category"`
				Tags        []string `json:"tags"`
			}
			if json.Unmarshal([]byte(e.content), &meta) == nil {
				if meta.Name != "" {
					s.Name = meta.Name
				}
				s.Version, s.Title = meta.Version, meta.Title
				s.Description, s.Category, s.Tags = meta.Description, meta.Category, meta.Tags
			}
			continue
		}
		s.Files = append(s.Files, skill.File{Path: name, Content: e.content, Size: len(e.content)})
	}
	if s.Content == "" && len(s.Files) == 0 {
		return nil, fmt.Errorf("%w: zip 内没有技能内容", skill.ErrHubResponse)
	}
	return s, nil
}

func isMetaFile(name string) bool {
	base := strings.ToLower(path.Base(name))
	return base == "_meta.json" || base == ".ds_store"
}

// commonPrefix 若所有条目都在同一个顶层目录下，返回该目录前缀（含 /）
func commonPrefix(entries []archiveEntry) string {
	if len(entries) == 0 {
		return ""
	}
	first := entries[0].name
	idx := strings.Index(first, "/")
	if idx <= 0 {
		return ""
	}
	prefix := first[:idx+1]
	for _, e := range entries {
		if !strings.HasPrefix(e.name, prefix) {
			return ""
		}
	}
	return prefix
}

func isZip(raw []byte) bool {
	return len(raw) > 4 && raw[0] == 'P' && raw[1] == 'K'
}
