package conversation

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go_agent/internal/biz/llm"
	"go_agent/internal/pkg/mediaauth"
	"os"
	"path/filepath"
	"strings"
)

const (
	// chatMaxImages 单轮随消息送给 LLM 的图片上限（控制 token 成本）
	chatMaxImages = 4
)

// chatLLM 会话默认模型自适应调用：有图片附件走带图调用（模型不支持时
// Manager 内部自动降级纯文本），否则走普通文本调用。
// source 为会话级默认数据源名（空 = 全局默认链路）：只影响本次调用的
// 数据源选择，命中失败自动回退默认链路，不修改全局配置。
func (u *UseCase) chatLLM(ctx context.Context, source, system, user string, atts []Attachment) (string, error) {
	images, err := imageDataURIs(atts)
	if err != nil {
		// 图片读盘失败不阻塞对话：退化为纯文本，附件以文字说明参与
		images = nil
	}
	return u.deps.LLM.ChatOpts(ctx, llm.ChatOptions{
		Source: strings.TrimSpace(source),
		System: system,
		User:   user,
		Images: images,
	})
}

// imageDataURIs 把图片附件读成 data URI（OpenAI 兼容 image_url 格式）。
// 最多取前 chatMaxImages 张；URL 必须是本服务签发的 /api/files/ 地址。
func imageDataURIs(atts []Attachment) ([]string, error) {
	var out []string
	for _, a := range atts {
		if len(out) >= chatMaxImages {
			break
		}
		if !a.IsImage() || strings.TrimSpace(a.URL) == "" {
			continue
		}
		rel, err := mediaDiskRel(a.URL)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(mediaRoot, filepath.FromSlash(rel)))
		if err != nil {
			return nil, err
		}
		mimeType := a.MIME
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		out = append(out, fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(data)))
	}
	return out, nil
}

// mediaDiskRel /api/files/{bucket}/{name} → {bucket}/{name}（拒绝路径穿越）。
// 地址可能带访问签名（?sig=…），先剥掉查询串再映射磁盘路径。
func mediaDiskRel(url string) (string, error) {
	url = mediaauth.PathOnly(url)
	rel := strings.TrimPrefix(url, mediaURLPrefix)
	if rel == url || strings.Contains(rel, "..") || strings.Contains(rel, "\\") {
		return "", fmt.Errorf("非法附件地址 %q", url)
	}
	return rel, nil
}

// mediaBlock 本轮附件的提示词说明块（视频无法解析内容，靠文字说明兜底）
func mediaBlock(atts []Attachment) string {
	if len(atts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("### 本轮附件（用户随消息上传）")
	for _, a := range atts {
		size := fmt.Sprintf("%.1fMB", float64(a.Size)/(1<<20))
		if a.IsImage() {
			fmt.Fprintf(&b, "\n- 图片 %s（%s, %s）：已随消息提供，若你具备视觉能力请直接查看分析",
				a.Name, a.MIME, size)
		} else {
			fmt.Fprintf(&b, "\n- 视频 %s（%s, %s）：内容无法直接解析，请基于用户文字说明回应，必要时提示上传关键帧",
				a.Name, a.MIME, size)
		}
	}
	b.WriteString("\n")
	return b.String()
}

// attachmentMeta meta 里记录的附件摘要
func attachmentMeta(atts []Attachment) map[string]any {
	if len(atts) == 0 {
		return nil
	}
	images, videos := 0, 0
	for _, a := range atts {
		switch {
		case a.IsImage():
			images++
		case a.IsVideo():
			videos++
		}
	}
	return map[string]any{"total": len(atts), "images": images, "videos": videos}
}

// attachmentTag 历史消息里的附件标注（LLM 需知道此前轮次带过媒体）
func attachmentTag(atts []Attachment) string {
	if len(atts) == 0 {
		return ""
	}
	images, videos, other := 0, 0, 0
	for _, a := range atts {
		switch {
		case a.IsImage():
			images++
		case a.IsVideo():
			videos++
		default:
			other++
		}
	}
	parts := make([]string, 0, 3)
	if images > 0 {
		parts = append(parts, fmt.Sprintf("图片×%d", images))
	}
	if videos > 0 {
		parts = append(parts, fmt.Sprintf("视频×%d", videos))
	}
	if other > 0 {
		parts = append(parts, fmt.Sprintf("文件×%d", other))
	}
	return "[附件：" + strings.Join(parts, "、") + "]"
}

// parseChatJSON 从模型输出中提取第一个平衡的 JSON 对象并解析
func parseChatJSON(text string) (*chatAction, error) {
	raw, err := extractJSON(text)
	if err != nil {
		return nil, err
	}
	var act chatAction
	if err := json.Unmarshal([]byte(raw), &act); err != nil {
		return nil, fmt.Errorf("JSON 解析失败: %w", err)
	}
	return &act, nil
}
