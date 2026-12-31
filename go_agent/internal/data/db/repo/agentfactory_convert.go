package repo

import (
	"encoding/json"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/data/db/models"
	"strings"
)

// taskToHistoryPO 任务池行 → 历史表行（字段同构拷贝）
func taskToHistoryPO(src models.AgentTaskPO) models.AgentTaskHistoryPO {
	return models.AgentTaskHistoryPO{
		ID:           src.ID,
		AgentDefID:   src.AgentDefID,
		AgentKey:     src.AgentKey,
		Title:        src.Title,
		Input:        src.Input,
		Status:       src.Status,
		Progress:     src.Progress,
		Result:       src.Result,
		ErrorMsg:     src.ErrorMsg,
		ParentTaskID: src.ParentTaskID,
		Depth:        src.Depth,
		ConvID:       src.ConvID,
		UserID:       src.UserID,
		TenantID:     src.TenantID,
		SnapshotID:   src.SnapshotID,
		Attempt:      src.Attempt,
		MaxAttempts:  src.MaxAttempts,
		// 委派能力随归档迁移：权限事故复盘时要回答「当时被下放了什么」
		DelegatedCaps: src.DelegatedCaps,
		// 死信原因是任务「为什么没救回来」的唯一线索，必须随归档迁移
		DeadLetterReason: src.DeadLetterReason,
		TraceID:          src.TraceID,
		CreatedAt:        src.CreatedAt,
		StartedAt:        src.StartedAt,
		FinishedAt:       src.FinishedAt,
	}
}

// taskHistoryToBiz 历史表行 → DO（Archived 恒为 true）
func taskHistoryToBiz(row models.AgentTaskHistoryPO) agentfactory.Task {
	t := agentfactory.Task{
		ID:               row.ID,
		AgentDefID:       row.AgentDefID,
		AgentKey:         row.AgentKey,
		Title:            row.Title,
		Input:            row.Input,
		Status:           row.Status,
		Progress:         row.Progress,
		Result:           row.Result,
		ErrorMsg:         row.ErrorMsg,
		ParentTaskID:     row.ParentTaskID,
		Depth:            row.Depth,
		ConvID:           row.ConvID,
		UserID:           row.UserID,
		TenantID:         row.TenantID,
		SnapshotID:       row.SnapshotID,
		Attempt:          row.Attempt,
		MaxAttempts:      row.MaxAttempts,
		DelegatedCaps:    decodeDelegatedCaps(row.DelegatedCaps),
		DeadLetterReason: row.DeadLetterReason,
		TraceID:          row.TraceID,
		CreatedAt:        row.CreatedAt,
		Archived:         true,
	}
	if row.StartedAt != nil {
		t.StartedAt = *row.StartedAt
	}
	if row.FinishedAt != nil {
		t.FinishedAt = *row.FinishedAt
	}
	return t
}

func taskToBiz(row models.AgentTaskPO) agentfactory.Task {
	t := agentfactory.Task{
		ID:           row.ID,
		AgentDefID:   row.AgentDefID,
		AgentKey:     row.AgentKey,
		Title:        row.Title,
		Input:        row.Input,
		Status:       row.Status,
		Progress:     row.Progress,
		Result:       row.Result,
		ErrorMsg:     row.ErrorMsg,
		ParentTaskID: row.ParentTaskID,
		Depth:        row.Depth,
		ConvID:       row.ConvID,
		UserID:       row.UserID,
		TenantID:     row.TenantID,
		SnapshotID:   row.SnapshotID,
		// nil = 未受限；'[]' = 受限且全禁（两者语义完全不同，不能折叠）
		DelegatedCaps: decodeDelegatedCaps(row.DelegatedCaps),

		Attempt:     row.Attempt,
		MaxAttempts: row.MaxAttempts,
		LeaseOwner:  row.LeaseOwner,
		// 死信原因
		DeadLetterReason: row.DeadLetterReason,
		TraceID:          row.TraceID,

		CreatedAt: row.CreatedAt,
	}
	if row.LeaseExpiresAt != nil {
		t.LeaseExpiresAt = *row.LeaseExpiresAt
	}
	if row.DeadlineAt != nil {
		t.DeadlineAt = *row.DeadlineAt
	}
	if row.NextAttemptAt != nil {
		t.NextAttemptAt = *row.NextAttemptAt
	}
	if row.StartedAt != nil {
		t.StartedAt = *row.StartedAt
	}
	if row.FinishedAt != nil {
		t.FinishedAt = *row.FinishedAt
	}
	return t
}

func taskFromBiz(t agentfactory.Task) models.AgentTaskPO {
	row := models.AgentTaskPO{
		ID:            t.ID,
		AgentDefID:    t.AgentDefID,
		AgentKey:      t.AgentKey,
		Title:         t.Title,
		Input:         t.Input,
		Status:        t.Status,
		Progress:      t.Progress,
		Result:        t.Result,
		ErrorMsg:      t.ErrorMsg,
		ParentTaskID:  t.ParentTaskID,
		Depth:         t.Depth,
		ConvID:        t.ConvID,
		UserID:        ownerOr(t.UserID),
		TenantID:      tenantOr(t.TenantID),
		SnapshotID:    t.SnapshotID,
		DelegatedCaps: encodeDelegatedCaps(t.DelegatedCaps),
		Attempt:       t.Attempt,
		MaxAttempts:   t.MaxAttempts,
		LeaseOwner:    t.LeaseOwner,

		DeadLetterReason: t.DeadLetterReason,
		TraceID:          t.TraceID,

		CreatedAt: t.CreatedAt,
	}
	row.LeaseExpiresAt = nilIfZero(t.LeaseExpiresAt)
	row.DeadlineAt = nilIfZero(t.DeadlineAt)
	row.NextAttemptAt = nilIfZero(t.NextAttemptAt)
	if !t.StartedAt.IsZero() {
		ts := t.StartedAt
		row.StartedAt = &ts
	}
	if !t.FinishedAt.IsZero() {
		tf := t.FinishedAt
		row.FinishedAt = &tf
	}
	return row
}

// taskSaveColumns 进度保存的更新集合：不含租约两列。
//
// 必须排除：执行期间续租协程会不断把 lease_expires_at 往后推，而内存里的 Task
// 还是认领那一刻的值。若进度保存（setProgress 每次工具调用都会写）把租约列一起
// 写回去，长任务的租约就被反复「重置」到认领时刻 + TTL，到期后被清扫协程当成
// 失联任务抢走——症状是「跑得好好的任务突然变 retry_wait」，极难查。
func taskSaveColumns(row models.AgentTaskPO) map[string]any {
	cols := taskUpdateColumns(row)
	delete(cols, "lease_owner")
	delete(cols, "lease_expires_at")
	return cols
}

// taskUpdateColumns 任务可变列的更新集合（进度保存 / 状态迁移 / 终态归档共用）。
//
// 集中一处：漏加一列的表现是「内存里是对的、库里没更新」，属于最难查的一类 bug；
// 租约与重试字段尤其如此——漏写 lease_expires_at 会让任务刚认领就被判定失联。
func taskUpdateColumns(row models.AgentTaskPO) map[string]any {
	return map[string]any{
		"status":             row.Status,
		"progress":           row.Progress,
		"result":             row.Result,
		"error_msg":          row.ErrorMsg,
		"started_at":         row.StartedAt,
		"finished_at":        row.FinishedAt,
		"attempt":            row.Attempt,
		"max_attempts":       row.MaxAttempts,
		"lease_owner":        row.LeaseOwner,
		"lease_expires_at":   row.LeaseExpiresAt,
		"deadline_at":        row.DeadlineAt,
		"next_attempt_at":    row.NextAttemptAt,
		"dead_letter_reason": row.DeadLetterReason,
		"snapshot_id":        row.SnapshotID,
		"delegated_caps":     row.DelegatedCaps,
		"trace_id":           row.TraceID,
	}
}

// encodeDelegatedCaps 委派上下文编码：nil 保持 NULL（未受限），非 nil 输出 JSON（含 "[]"）
func encodeDelegatedCaps(caps []string) *string {
	if caps == nil {
		return nil
	}
	raw := encodeStrings(caps)
	return &raw
}

// decodeDelegatedCaps 委派上下文解码：NULL → nil（未受限），"[]" → 空切片（全禁）
func decodeDelegatedCaps(raw *string) []string {
	if raw == nil {
		return nil
	}
	return decodeStrings(*raw)
}

// encodeStrings JSON 字符串数组列编码：空集必须输出 "[]"（MySQL JSON 列拒收空串）
func encodeStrings(list []string) string {
	if len(list) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// decodeStrings JSON 字符串数组列解码：空串/非法 JSON 一律按空数组降级
func decodeStrings(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []string{}
	}
	if out == nil {
		out = []string{}
	}
	return out
}
