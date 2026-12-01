package rag

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// 壳页样本：workbuddy.link 发布页的实际结构（正文全靠 JS 拉产物文件）
const testShell = `<!DOCTYPE html><html lang="zh-CN"><head><title>WorkBuddy OPC 白皮书</title>
<script>window.__toCdnUrl=(url)=>{return 'https://static.example.com/'+url};</script></head>
<body><div id="root"></div>
<script>window.__DATA__={"pageId":"FVCdAodl3HBHMMPypCogBi","artifact":{"artifacts":[{"path":"janus.data.json"},{"path":"opc-whitepaper-mobile.html"}],"url":"https://cdn.example.com/page/FVCdAodl3HBHMMPypCogBi/4/","creator":"u1"}};</script>
</body></html>`

func TestArtifactCandidates(t *testing.T) {
	base, paths := artifactCandidates(testShell)
	if base != "https://cdn.example.com/page/FVCdAodl3HBHMMPypCogBi/4" {
		t.Fatalf("base = %q, 想要去掉尾斜杠的产物基址", base)
	}
	if len(paths) != 1 || paths[0] != "opc-whitepaper-mobile.html" {
		t.Fatalf("paths = %v, 想要只留 .html（json 不算）", paths)
	}

	// 没有 artifacts 关键字：返回空，不误抓
	if b, p := artifactCandidates("<html>plain</html>"); b != "" || p != nil {
		t.Fatalf("普通页面不应解析出产物: %q %v", b, p)
	}

	// 路径超过 3 个只取前 3 个，防止清单异常时狂抓
	many := `"artifacts":[{"path":"a.html"},{"path":"b.html"},{"path":"c.html"},{"path":"d.html"}],"url":"https://cdn.example/x/"}`
	_, p3 := artifactCandidates(many)
	if len(p3) != 3 {
		t.Fatalf("paths = %v, 想要最多 3 个", p3)
	}
}

func TestSPAShellDetection(t *testing.T) {
	// 壳页正文（title 之外只有空 div）：转文本后应低于 spaShellRunes
	text, _, _ := htmlToText(testShell)
	if utf8.RuneCountInString(text) >= spaShellRunes {
		t.Fatalf("壳页正文 %d 字应低于阈值 %d", utf8.RuneCountInString(text), spaShellRunes)
	}

	// 常规页面（正文 > 阈值）不应触发回退：构造 300 字正文验证
	long := strings.Repeat("这是一段足够长的正常正文内容，用于验证阈值判定逻辑。", 30)
	longHTML := "<html><body><p>" + long + "</p></body></html>"
	text2, _, _ := htmlToText(longHTML)
	if utf8.RuneCountInString(text2) < spaShellRunes {
		t.Fatalf("正常正文 %d 字应高于阈值 %d", utf8.RuneCountInString(text2), spaShellRunes)
	}
}
