package graphrag

import (
	"context"
	"fmt"
	"go_agent/internal/biz/prompt"
	"sort"
	"strings"

	"github.com/go-kratos/kratos/v3/log"
)

// generate 组装图谱上下文与证据，调用 LLM 生成
// generate 生成答案。scope 为文档白名单：非空时证据解析再按它过滤一遍
// （scopeByDocs 已裁过引用，这里是第二道闸——防止将来有人改动裁剪逻辑
// 或从别的路径拼进未裁剪的实体）。
func (s *Service) generate(ctx context.Context, question string, g *graph, rels []Relation, scope []string) (*GraphAnswer, error) {
	ents := make([]Entity, 0, len(g.entities))
	for _, e := range g.entities {
		ents = append(ents, *e)
	}
	// 实体按出现频率降序，控制上下文规模
	sort.Slice(ents, func(i, j int) bool { return ents[i].Freq > ents[j].Freq })
	if len(ents) > 30 {
		ents = ents[:30]
	}
	sort.SliceStable(rels, func(i, j int) bool { return rels[i].Weight > rels[j].Weight })
	if len(rels) > 40 {
		rels = rels[:40]
	}

	var sb strings.Builder
	sb.WriteString("知识图谱实体：\n")
	for i, e := range ents {
		fmt.Fprintf(&sb, "[E%d] %s（%s，出现%d次）：%s\n", i+1, e.Name, e.Type, e.Freq, e.Description)
	}
	sb.WriteString("\n知识图谱关系：\n")
	for i, r := range rels {
		fmt.Fprintf(&sb, "[R%d] %s --%s--> %s：%s\n", i+1, r.Source, r.Relation, r.Target, r.Description)
	}

	// 5. 解析实体/关系引用的原文证据
	evidence := s.resolveEvidence(ctx, g, rels, 6, scope)
	if len(evidence) > 0 {
		sb.WriteString("\n相关原文片段：\n")
		for i, ev := range evidence {
			fmt.Fprintf(&sb, "[D%d] %s\n", i+1, ev)
		}
	}

	systemPrompt := renderPrompt(ctx, s.prompts, prompt.KeyGraphSystem, nil)
	userPrompt := renderPrompt(ctx, s.prompts, prompt.KeyGraphUser, map[string]string{
		"context":  sb.String(),
		"question": question,
	})

	ans, err := s.llm.Chat(ctx, systemPrompt, userPrompt)
	if err != nil {
		return nil, fmt.Errorf("generate: %w", err)
	}

	return &GraphAnswer{
		Question:  question,
		Answer:    ans,
		Entities:  ents,
		Relations: rels,
		Evidence:  evidence,
	}, nil
}

// resolveEvidence 解析 chunk 引用，取回原文片段（按 freq/weight 优先级截断）。
// scope 非空时只解析白名单内的文档引用。
func (s *Service) resolveEvidence(ctx context.Context, g *graph, rels []Relation, max int, scope []string) []string {
	if s.evidence == nil {
		return nil
	}
	var allowed map[string]struct{}
	if len(scope) > 0 {
		allowed = make(map[string]struct{}, len(scope))
		for _, id := range scope {
			allowed[id] = struct{}{}
		}
	}
	byDoc := make(map[string][]int64)
	addRef := func(ref string) {
		i := strings.LastIndex(ref, "#")
		if i <= 0 || i == len(ref)-1 {
			return
		}
		if allowed != nil {
			if _, ok := allowed[ref[:i]]; !ok {
				return
			}
		}
		var idx int64
		if _, err := fmt.Sscanf(ref[i+1:], "%d", &idx); err != nil {
			return
		}
		docID := ref[:i]
		byDoc[docID] = append(byDoc[docID], idx)
	}
	for _, e := range g.entities {
		for _, r := range e.ChunkRefs {
			addRef(r)
		}
	}
	for _, r := range rels {
		for _, ref := range r.ChunkRefs {
			addRef(ref)
		}
	}
	if len(byDoc) == 0 {
		return nil
	}

	var out []string
	for docID, idxs := range byDoc {
		if len(out) >= max {
			break
		}
		if len(idxs) > 10 {
			idxs = idxs[:10]
		}
		texts, err := s.evidence.Texts(ctx, docID, idxs)
		if err != nil {
			continue // 证据获取失败不阻断主流程
		}
		for _, t := range texts {
			out = append(out, t)
			if len(out) >= max {
				break
			}
		}
	}
	return out
}

func refOf(docID string, idx int) string {
	return fmt.Sprintf("%s#%d", docID, idx)
}

// renderPrompt 渲染提示词：管理端生效版本优先，异常时回落内置默认。
func renderPrompt(ctx context.Context, p Prompter, key string, vars map[string]string) string {
	if p != nil {
		s, err := p.Render(ctx, key, vars)
		if err == nil && strings.TrimSpace(s) != "" {
			return s
		}
		if err != nil {
			log.Warn("[graphrag] 渲染提示词失败，回落内置默认", "key", key, "err", err)
		}
	}
	if s, ok := prompt.RenderBuiltin(key, vars); ok {
		return s
	}
	return ""
}

func entityContent(e Entity) string {
	return fmt.Sprintf("%s %s: %s", e.Name, e.Type, e.Description)
}

func relationContent(r Relation) string {
	return fmt.Sprintf("%s --%s--> %s: %s", r.Source, r.Relation, r.Target, r.Description)
}
