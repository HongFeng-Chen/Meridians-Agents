package skill

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// Stats 规模统计
func (u *UseCase) Stats(ctx context.Context) (Stats, error) {
	return u.repo.Stats(ctx)
}

// materialize 把技能写到 syncDir/<name>/（SKILL.md + 文件 + manifest.json）
func (u *UseCase) materialize(s *Skill) error {
	if u.syncDir == "" || s == nil || s.Name == "" {
		return nil
	}
	root, err := filepath.Abs(u.syncDir)
	if err != nil {
		return fmt.Errorf("解析技能目录: %w", err)
	}
	target := filepath.Join(root, s.Name)
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("清理技能目录 %s: %w", target, err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return fmt.Errorf("创建技能目录 %s: %w", target, err)
	}
	if s.Content != "" {
		if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte(s.Content), 0o644); err != nil {
			return err
		}
	}
	for _, f := range s.Files {
		dest := filepath.Join(target, filepath.FromSlash(path.Clean(f.Path)))
		if !strings.HasPrefix(dest, target+string(os.PathSeparator)) {
			return fmt.Errorf("%w: %s", ErrInvalidFile, f.Path)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dest, []byte(f.Content), 0o644); err != nil {
			return err
		}
	}
	meta := map[string]any{
		"name":         s.Name,
		"version":      s.Version,
		"title":        s.Title,
		"description":  s.Description,
		"category":     s.Category,
		"tags":         s.Tags,
		"source":       s.Source,
		"source_url":   s.SourceURL,
		"checksum":     s.Checksum,
		"enabled":      s.Enabled,
		"execution":    s.Execution.Normalized(),
		"installed_at": s.InstalledAt,
	}
	raw, _ := json.MarshalIndent(meta, "", "  ")
	return os.WriteFile(filepath.Join(target, manifestName), raw, 0o644)
}

// removeDir 删除技能落盘目录（不存在视为成功）
func (u *UseCase) removeDir(name string) {
	if u.syncDir == "" || name == "" || !validName(name) {
		return
	}
	root, err := filepath.Abs(u.syncDir)
	if err != nil {
		return
	}
	if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
		log.Warn("[skill] 删除技能目录失败", "name", name, "err", err)
	}
}

func validName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if i == 0 && !ok {
			return false
		}
		if !ok && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// validFilePath 只允许技能目录内的相对路径
func validFilePath(p string) bool {
	if p == "" || len(p) > 512 || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return false
	}
	if strings.Contains(p, "..") || strings.Contains(p, `\`) {
		return false
	}
	clean := path.Clean(p)
	return clean != "." && clean != ".." && !strings.HasPrefix(clean, "../")
}

func checksum(content string, files []File) string {
	h := sha256.New()
	h.Write([]byte(content))
	cp := make([]File, len(files))
	copy(cp, files)
	sort.Slice(cp, func(i, j int) bool { return cp[i].Path < cp[j].Path })
	for _, f := range cp {
		h.Write([]byte(f.Path))
		h.Write([]byte{0})
		h.Write([]byte(f.Content))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func cleanTags(tags []string) []string {
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// envDuration 读时长型环境变量（"45s" / "5m"），缺失或非法用默认值
func envDuration(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

// envIntValue 读整型环境变量，缺失或非法用默认值
func envIntValue(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return def
	}
	return n
}
