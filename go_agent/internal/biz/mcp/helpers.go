package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// pushVectors 重新计算并写入给定工具的向量（含 is_enabled 标量）。
// 空列表直接返回：调用方不必判断。
func (u *UseCase) pushVectors(ctx context.Context, tools []Tool) error {
	if len(tools) == 0 {
		return nil
	}
	if err := u.ensureVectorStore(ctx); err != nil {
		return fmt.Errorf("工具向量集合不可用: %w", err)
	}
	texts := make([]string, 0, len(tools))
	for _, t := range tools {
		texts = append(texts, t.EmbeddingText())
	}
	vecs, err := u.emb.Embed(ctx, texts)
	if err != nil {
		return fmt.Errorf("%d 个工具向量化失败（元数据已保存，向量未更新）: %w", len(tools), err)
	}
	if len(vecs) != len(tools) {
		return fmt.Errorf("向量数量不匹配: %d 个工具 / %d 条向量", len(tools), len(vecs))
	}
	if err := u.vec.Upsert(ctx, tools, vecs); err != nil {
		return fmt.Errorf("写入工具向量失败: %w", err)
	}
	_ = u.repo.MarkVectorized(ctx, idsOf(tools), true)
	for i := range tools {
		tools[i].Vectorized = true
	}
	return nil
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

// buildTools 远端工具 → DO（唯一名 = 命名空间__工具名）
func buildTools(s Server, remote []RemoteTool) []Tool {
	ns := s.EffectiveNamespace()
	out := make([]Tool, 0, len(remote))
	seen := make(map[string]bool, len(remote))
	for _, rt := range remote {
		unique := uniqueToolName(ns, rt.Name)
		if seen[unique] {
			continue
		}
		seen[unique] = true
		out = append(out, Tool{
			ServerID:     s.ID,
			ServerName:   s.Name,
			Namespace:    ns,
			ToolName:     rt.Name,
			UniqueName:   unique,
			DisplayName:  firstNonEmpty(rt.Title, rt.Name),
			Description:  rt.Description,
			InputSchema:  compactJSON(rt.InputSchema),
			OutputSchema: compactJSON(rt.OutputSchema),
			Tags:         annotationTags(rt.Annotations),
			Enabled:      true,
			Idempotent:   true, // 新工具默认开启幂等，可在工具列表「幂等设置」里关闭
		})
	}
	return out
}

// uniqueToolName 拼接全局唯一名，超长截断（优先保留工具名）
func uniqueToolName(namespace, tool string) string {
	ns := sanitizeName(namespace)
	name := sanitizeName(tool)
	if ns == "" {
		ns = DefaultNamespace
	}
	full := ns + "__" + name
	r := []rune(full)
	if len(r) <= maxToolNameLen {
		return full
	}
	// 截断命名空间，保留完整的工具名
	keep := maxToolNameLen - len([]rune(name)) - 2
	if keep < 1 {
		return string(r[:maxToolNameLen])
	}
	return string([]rune(ns)[:keep]) + "__" + name
}

// sanitizeName 去掉空白与分隔歧义字符
func sanitizeName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, " ", "_")
	return s
}

func compactJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		return buf.String()
	}
	return string(raw)
}

// annotationTags 把 MCP 工具注解（hints）转成可检索标签
func annotationTags(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	tags := make([]string, 0, 4)
	add := func(key, tag string) {
		if v, ok := m[key].(bool); ok && v {
			tags = append(tags, tag)
		}
	}
	add("readOnlyHint", "read-only")
	add("destructiveHint", "destructive")
	add("idempotentHint", "idempotent")
	add("openWorldHint", "open-world")
	return tags
}

func idsOf(tools []Tool) []uint64 {
	out := make([]uint64, 0, len(tools))
	for _, t := range tools {
		if t.ID > 0 {
			out = append(out, t.ID)
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
