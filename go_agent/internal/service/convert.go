package service

// 跨服务复用的转换小工具：时间格式、三态布尔解析、弱类型 map 取值。
// 领域模型 ↔ 协议的逐字段映射放在各域的 *_convert.go。

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// timeLayout 契约里所有时间字段的格式（与 Go time.Time 的 JSON 输出一致）。
const timeLayout = time.RFC3339

// formatTime 时间按 RFC3339 输出；零值返回空串，避免前端显示 0001-01-01。
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(timeLayout)
}

// formatTimePtr 指针时间；nil 或零值返回空串。
func formatTimePtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return formatTime(*t)
}

// parseBoolFilter 解析查询参数里的三态布尔："1/true/yes" → true，
// "0/false/no" → false，其余（含空串）→ nil（不过滤）。
func parseBoolFilter(s string) *bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes":
		v := true
		return &v
	case "0", "false", "no":
		v := false
		return &v
	default:
		return nil
	}
}

// anyInt / anyString / anyBool 宽容地从 map[string]any 取值（biz 层混用 int / int64）。
func anyInt(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

func anyString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func anyBool(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

// intPtr proto 的 optional int32 → 领域层指针（nil 表示"不修改"）
func intPtr(p *int32) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}

// limitOrDefault 解析分页参数（默认值兜底，上限 200）。
func limitOrDefault(raw string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return def
	}
	if n > 200 {
		return 200
	}
	return n
}

// parsePositiveUint 解析正整数查询参数。
func parsePositiveUint(raw string) (uint64, error) {
	n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("invalid uint query: %q", raw)
	}
	return n, nil
}
