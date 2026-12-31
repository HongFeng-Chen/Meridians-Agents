package service

// 提示词领域模型 ↔ 协议消息的转换。
// 约定：只做字段搬运，业务规则留在 internal/biz/prompt。

import (
	v1 "go_agent/api/prompt/v1"
	"go_agent/internal/biz/prompt"
	"time"
)

func toPrompt(p prompt.Prompt) *v1.Prompt {
	return &v1.Prompt{
		Key:           p.Key,
		Name:          p.Name,
		Scene:         p.Scene,
		Description:   p.Description,
		Tags:          p.Tags,
		ActiveVersion: int32(p.ActiveVersion),
		Builtin:       p.Builtin,
		VersionCount:  int32(p.VersionCount),
		CreatedAt:     p.CreatedAt.Format(time.RFC3339),
		UpdatedAt:     p.UpdatedAt.Format(time.RFC3339),
	}
}

func toVersion(v prompt.Version) *v1.Version {
	return &v1.Version{
		PromptKey:   v.PromptKey,
		Version:     int32(v.Version),
		Content:     v.Content,
		Variables:   v.Variables,
		Temperature: v.Temperature,
		MaxTokens:   int32(v.MaxTokens),
		Note:        v.Note,
		Author:      v.Author,
		Active:      v.Active,
		CreatedAt:   v.CreatedAt.Format(time.RFC3339),
	}
}

func toDetail(d *prompt.Detail) *v1.Detail {
	if d == nil {
		return nil
	}
	meta := toPrompt(d.Prompt)
	out := &v1.Detail{
		Key:           meta.Key,
		Name:          meta.Name,
		Scene:         meta.Scene,
		Description:   meta.Description,
		Tags:          meta.Tags,
		ActiveVersion: meta.ActiveVersion,
		Builtin:       meta.Builtin,
		VersionCount:  meta.VersionCount,
		CreatedAt:     meta.CreatedAt,
		UpdatedAt:     meta.UpdatedAt,
	}
	if d.Active != nil {
		out.Active = toVersion(*d.Active)
	}
	return out
}
