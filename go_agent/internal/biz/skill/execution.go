package skill

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go_agent/internal/pkg/egress"
	"go_agent/internal/pkg/identity"
	"strings"
	"time"
	"unicode/utf8"
)

// GetExecution 查询执行记录（异步模式轮询用；同步模式排障用）
func (u *UseCase) GetExecution(ctx context.Context, id string) (*Execution, error) {
	if u.rt == nil {
		return nil, fmt.Errorf("技能运行时未接线")
	}
	return u.rt.GetExecution(ctx, strings.TrimSpace(id))
}

// ListExecutions 执行记录列表（租户隔离：非管理员只看自己的）
func (u *UseCase) ListExecutions(ctx context.Context, f ExecutionFilter) ([]Execution, error) {
	if u.rt == nil {
		return nil, fmt.Errorf("技能运行时未接线")
	}
	return u.rt.ListExecutions(ctx, f)
}

// CancelExecution 取消排队中的执行（running 不强行中断远端调用，只标记不再派发）
func (u *UseCase) CancelExecution(ctx context.Context, id string) (*Execution, error) {
	exec, err := u.GetExecution(ctx, id)
	if err != nil {
		return nil, err
	}
	if exec.Done() {
		return exec, nil
	}
	if exec.Status != ExecQueued {
		// 已在执行：交给 Worker 侧超时/幂等处理，这里不假装取消成功
		return exec, fmt.Errorf("执行已开始（%s），无法取消；请等待超时或结果", exec.Status)
	}
	now := time.Now()
	exec.Status = ExecCanceled
	exec.FinishedAt = &now
	exec.UpdatedAt = now
	if err := u.rt.UpdateExecution(ctx, exec); err != nil {
		return nil, err
	}
	return exec, nil
}

// withIdentity 用请求身份兜底：调用方（Agent / API）没传就从 context 取
func withIdentity(ctx context.Context, req RuntimeRequest) RuntimeRequest {
	if req.TenantID == "" || req.UserID == "" {
		info := identity.From(ctx)
		if req.TenantID == "" {
			req.TenantID = info.TenantID
		}
		if req.UserID == "" {
			req.UserID = info.UserID
		}
	}
	return req
}

// handlerOf Worker 侧实现名：技能没配 handler 时用技能名兜底
func handlerOf(sk *Skill, spec ExecutionSpec) string {
	if h := strings.TrimSpace(spec.Handler); h != "" {
		return h
	}
	return sk.Name
}

// newExecutionID 生成执行 ID（时间前缀 + 随机后缀，便于按时间排序与定位）
func newExecutionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "exec_" + hex.EncodeToString(b[:])
}

// idemDigest 默认幂等键：任务 + 技能 + 参数摘要
func idemDigest(taskID, skillName string, input map[string]any) string {
	raw, _ := json.Marshal(input)
	sum := sha256Hex(string(raw))
	if taskID == "" {
		return skillName + ":" + sum[:16]
	}
	return fmt.Sprintf("%s:%s:%s", taskID, skillName, sum[:16])
}

func encodePayload(v any) string {
	if v == nil {
		return ""
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return truncate(string(raw), maxRecordPayload)
}

func decodeOutput(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	out := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string]any{"raw": raw}
	}
	return out
}

// renderWorkerText 远程结果 → LLM 可读文本（状态 + 结果 JSON + 落点信息）
func renderWorkerText(skillName, status string, output map[string]any, errMsg, workerID string, attempts int, replayed bool) string {
	var b strings.Builder
	switch status {
	case ExecSucceeded:
		fmt.Fprintf(&b, "[技能 %s 执行成功]", skillName)
	case ExecQueued:
		fmt.Fprintf(&b, "[技能 %s 已入队]", skillName)
	case ExecTimeout:
		fmt.Fprintf(&b, "[技能 %s 执行超时]", skillName)
	default:
		fmt.Fprintf(&b, "[技能 %s 执行失败]", skillName)
	}
	if workerID != "" {
		fmt.Fprintf(&b, " worker=%s", workerID)
	}
	if attempts > 1 {
		fmt.Fprintf(&b, " 尝试=%d", attempts)
	}
	if replayed {
		b.WriteString("（幂等回放，未重复执行）")
	}
	b.WriteString("\n")
	if len(output) > 0 {
		raw, _ := json.Marshal(output)
		b.WriteString(truncate(string(raw), maxResultText))
		b.WriteString("\n")
	}
	if errMsg != "" {
		b.WriteString("原因：" + truncate(errMsg, 600))
	}
	return strings.TrimSpace(b.String())
}

// truncate 按字符截断（避免切坏 UTF-8）
func truncate(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	rs := []rune(s)
	return string(rs[:n]) + "…"
}

func validateEndpoint(endpoint string) error {
	if err := egress.ValidateURL(endpoint); err != nil {
		return fmt.Errorf("%w: endpoint %q（%v）", ErrInvalidURL, endpoint, err)
	}
	return nil
}

// sha256Hex 参数摘要（幂等键用）
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
