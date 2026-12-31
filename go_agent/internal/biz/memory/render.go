package memory

import (
	"context"
	"fmt"
	"go_agent/internal/biz/prompt"
	"go_agent/internal/biz/rag/graphrag"
	"strings"

	"github.com/go-kratos/kratos/v3/log"
)

// render 渲染提示词：管理端生效版本优先，异常时回落内置默认。
func (u *UseCase) render(ctx context.Context, key string, vars map[string]string) string {
	if u.prompts != nil {
		s, err := u.prompts.Render(ctx, key, vars)
		if err == nil && strings.TrimSpace(s) != "" {
			return s
		}
		if err != nil {
			log.Warn("[memory] 渲染提示词失败，回落内置默认", "key", key, "err", err)
		}
	}
	if s, ok := prompt.RenderBuiltin(key, vars); ok {
		return s
	}
	return ""
}

// renderHistory 短期历史 -> 文本
func renderHistory(msgs []Message) string {
	if len(msgs) == 0 {
		return "（无历史对话）"
	}
	var sb strings.Builder
	for _, m := range msgs {
		role := m.Role
		if role == "assistant" {
			role = "助手"
		} else if role == "user" {
			role = "用户"
		}
		fmt.Fprintf(&sb, "%s：%s\n", role, m.Content)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// renderRecall 召回结果 -> 编号化文本上下文
func renderRecall(r *RecallResult) string {
	var sb strings.Builder
	if len(r.Memories) > 0 {
		sb.WriteString("相关长期记忆：\n")
		for i, m := range r.Memories {
			fmt.Fprintf(&sb, "[M%d] (%s, 重要度%d) %s\n", i+1, m.Kind, m.Importance, m.Content)
		}
	}
	if r.Graph != nil && (len(r.Graph.Entities) > 0 || len(r.Graph.Relations) > 0) {
		sb.WriteString("\n记忆图谱：\n实体：\n")
		for i, e := range r.Graph.Entities {
			fmt.Fprintf(&sb, "[E%d] %s（%s）：%s\n", i+1, e.Name, e.Type, e.Description)
		}
		sb.WriteString("关系：\n")
		for i, rel := range r.Graph.Relations {
			fmt.Fprintf(&sb, "[R%d] %s --%s--> %s\n", i+1, rel.Source, rel.Relation, rel.Target)
		}
	}
	if sb.Len() == 0 {
		return "（没有找到相关记忆）"
	}
	return strings.TrimRight(sb.String(), "\n")
}

// entityContent / relationContent 与 graphrag.Service 保持一致的向量化文本格式
func entityContent(e graphrag.Entity) string {
	return fmt.Sprintf("%s %s: %s", e.Name, e.Type, e.Description)
}

func relationContent(r graphrag.Relation) string {
	return fmt.Sprintf("%s --%s--> %s: %s", r.Source, r.Relation, r.Target, r.Description)
}

// normName / mergeRefs 与 graphrag 包一致的归一化与引用合并
func normName(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 32
		}
		out = append(out, c)
	}
	return string(out)
}

func mergeRefs(a, b []string) []string {
	seen := make(map[string]struct{}, len(a))
	for _, s := range a {
		seen[s] = struct{}{}
	}
	out := a
	for _, s := range b {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}
