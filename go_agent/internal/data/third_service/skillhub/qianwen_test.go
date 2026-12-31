package skillhub

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// qwEnvelope 组一层千问网关响应：外层 code=200，内层 Message/Data
func qwEnvelope(inner any) map[string]any {
	return map[string]any{
		"requestId": "req-1",
		"code":      "200",
		"message":   nil,
		"data": map[string]any{
			"Message": "成功",
			"Data":    inner,
		},
	}
}

func TestQWHostDetect(t *testing.T) {
	cases := map[string]bool{
		"https://www.qianwenai.com/hub/skills": true,
		"https://qianwenai.com":                true,
		"https://cli.qianwenai.com/x":          true,
		"https://skillhub.cn":                  false,
		"https://evil.com/qianwenai.com":       false, // 路径里带域名不算
		"":                                     false,
	}
	for in, want := range cases {
		if got := isQianwenHub(in); got != want {
			t.Fatalf("isQianwenHub(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestQWSplitName(t *testing.T) {
	p, s := splitQWName("@user_2ckqg/satloot-pdf-tools")
	if p != "@user_2ckqg" || s != "satloot-pdf-tools" {
		t.Fatalf("scoped: %q / %q", p, s)
	}
	p, s = splitQWName("plain-skill")
	if p != "" || s != "plain-skill" {
		t.Fatalf("bare: %q / %q", p, s)
	}
}

func TestQWSearch(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("请求体无法解析: %v", err)
		}
		if gotBody["product"] != "WebsitePortal" || gotBody["action"] != "SearchHub" {
			t.Fatalf("product/action 异常: %v", gotBody)
		}
		params := gotBody["params"].(map[string]any)
		if params["Query"] != "pdf" || params["PageSize"] != "5" {
			t.Fatalf("params 异常: %v", params)
		}
		_ = json.NewEncoder(w).Encode(qwEnvelope(map[string]any{
			"TotalCount": 2,
			"Items": []map[string]any{
				{"ResourceName": "pdf-tools", "CurrentVersion": "0.1.1", "DisplayName": "PDF 工具箱",
					"Description": "合并拆分", "Channel": "千问AI平台", "Tag": "general-tools", "HeatValue": 139,
					"Provider": map[string]any{"ProviderId": "@user_2ckqg", "ProviderName": "刘焉"}},
				{"ResourceName": "", "CurrentVersion": "x"}, // 无名条目跳过
			},
		}))
	}))
	defer srv.Close()
	defer func(u string) { qwGatewayURL = u }(qwGatewayURL)
	qwGatewayURL = srv.URL

	list, err := newClient().Search(context.Background(), hubOf("https://www.qianwenai.com/hub/skills"), "pdf", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("应只有 1 条有效结果: %+v", list)
	}
	it := list[0]
	if it.Name != "pdf-tools" || it.Version != "0.1.1" || it.Downloads != 139 {
		t.Fatalf("字段映射异常: %+v", it)
	}
	if it.Title != "PDF 工具箱" || len(it.Tags) != 1 || it.Tags[0] != "general-tools" {
		t.Fatalf("标题/标签异常: %+v", it)
	}
}

func TestQWSearchNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "200",
			"data": map[string]any{"Message": "请求的资源不存在", "Code": "NOT_FOUND", "Success": false},
		})
	}))
	defer srv.Close()
	defer func(u string) { qwGatewayURL = u }(qwGatewayURL)
	qwGatewayURL = srv.URL

	_, err := newClient().Search(context.Background(), hubOf("https://www.qianwenai.com/hub/skills"), "x", 5)
	if err == nil || !strings.Contains(err.Error(), "请求的资源不存在") {
		t.Fatalf("NOT_FOUND 应转成业务错误: %v", err)
	}
}

func TestQWFetchZip(t *testing.T) {
	// zip 包：SKILL.md + 脚本，顶层目录自动去掉
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range []struct{ name, content string }{
		{"pdf-tools/SKILL.md", "# PDF 工具箱"},
		{"pdf-tools/scripts/run.py", "print(1)"},
	} {
		w, _ := zw.Create(f.name)
		w.Write([]byte(f.content))
	}
	zw.Close()
	zipBytes := buf.Bytes()

	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pkg/pdf-tools.zip" {
			w.Header().Set("Content-Type", "application/zip")
			w.Write(zipBytes)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		action := body["action"].(string)
		switch action {
		case "GetHubSkillDownload":
			params := body["params"].(map[string]any)
			if params["SkillName"] != "pdf-tools" || params["Provider"] != "@user_2ckqg" {
				t.Fatalf("下载参数异常: %v", params)
			}
			_ = json.NewEncoder(w).Encode(qwEnvelope(map[string]any{"OssUrl": ts.URL + "/pkg/pdf-tools.zip"}))
		case "GetHubSkill":
			_ = json.NewEncoder(w).Encode(qwEnvelope(map[string]any{
				"DisplayName": "PDF 工具箱", "Description": "合并拆分",
				"Channel":  "千问AI平台",
				"Versions": []map[string]any{{"Version": "0.1.1", "IsLatest": true}},
				"Tags":     []map[string]any{{"TagName": "通用工具"}},
			}))
		default:
			t.Fatalf("unexpected action %s", action)
		}
	}))
	defer ts.Close()
	defer func(u string) { qwGatewayURL = u }(qwGatewayURL)
	qwGatewayURL = ts.URL

	s, err := newClient().Fetch(context.Background(), hubOf("https://www.qianwenai.com/hub/skills"), "@user_2ckqg/pdf-tools", "latest")
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "@user_2ckqg/pdf-tools" || s.Version != "0.1.1" {
		t.Fatalf("名称/版本异常: %+v", s)
	}
	if s.Title != "PDF 工具箱" || s.Content != "# PDF 工具箱" || len(s.Files) != 1 {
		t.Fatalf("zip 解析/详情补齐异常: %+v", s)
	}
}
