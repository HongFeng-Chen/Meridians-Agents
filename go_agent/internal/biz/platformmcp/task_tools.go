package platformmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/pkg/identity"
	"strings"
)

func (u *UseCase) listTasks(ctx context.Context, a args) (string, error) {
	f := agentfactory.TaskFilter{
		AgentKey: a.str("agent_key"),
		Status:   a.str("status"),
		Keyword:  a.str("keyword"),
		ConvID:   a.str("conv_id"),
		RootOnly: !a.boolean("include_children", false),
		Limit:    a.integer("limit", 20, 1, 100),
		// 平台 MCP 工具同样按调用方身份收窄，避免跨租户/跨用户列出他人任务
		TenantID: identity.TenantID(ctx),
		UserID:   identity.UserID(ctx),
	}
	tasks, err := u.tasks.ListTasks(ctx, f)
	if err != nil {
		return "", fmt.Errorf("查询任务列表失败: %w", err)
	}
	items := make([]map[string]any, 0, len(tasks))
	for _, t := range tasks {
		items = append(items, map[string]any{
			"task_id":        t.ID,
			"agent_key":      t.AgentKey,
			"title":          clip(t.Title, 120),
			"status":         t.Status,
			"progress":       t.Progress,
			"conv_id":        t.ConvID,
			"parent_task_id": t.ParentTaskID,
			"created_at":     ts(t.CreatedAt),
			"finished_at":    ts(t.FinishedAt),
		})
	}
	return encode(map[string]any{
		"count": len(items),
		"tasks": items,
		"hint":  "用 get_task 看详情，get_task_trace 看执行链路，list_operation_histories 看工具/召回明细",
	})
}

func (u *UseCase) getTask(ctx context.Context, a args) (string, error) {
	id := uint64(a.integer("task_id", 0, 0, 0))
	if id == 0 {
		return "", fmt.Errorf("task_id 必填")
	}
	t, err := u.tasks.GetTask(ctx, id)
	if err != nil {
		return "", fmt.Errorf("查询任务失败: %w", err)
	}
	out := map[string]any{
		"task_id":        t.ID,
		"agent_key":      t.AgentKey,
		"status":         t.Status,
		"progress":       t.Progress,
		"conv_id":        t.ConvID,
		"parent_task_id": t.ParentTaskID,
		"depth":          t.Depth,
		"created_at":     ts(t.CreatedAt),
		"started_at":     ts(t.StartedAt),
		"finished_at":    ts(t.FinishedAt),
		"duration_ms":    durationMS(t.StartedAt, t.FinishedAt),
		"input":          clip(t.Input, 2000),
		"result":         clip(t.Result, 3000),
		"error":          clip(t.ErrorMsg, 1000),
	}
	if a.boolean("include_children", true) {
		children, err := u.tasks.ListTasks(ctx, agentfactory.TaskFilter{ParentTaskID: id, Limit: 50})
		if err == nil && len(children) > 0 {
			brief := make([]map[string]any, 0, len(children))
			for _, c := range children {
				brief = append(brief, map[string]any{
					"task_id": c.ID, "agent_key": c.AgentKey, "status": c.Status,
					"title": clip(c.Title, 80), "depth": c.Depth,
				})
			}
			out["children"] = brief
		}
	}
	out["hint"] = "用 get_task_trace 查看该任务的思考/工具调用/最终答案"
	return encode(out)
}

// traceStat 汇总链路特征，便于 Agent 直接引用而不是自己数事件
type traceStat struct {
	Events      int `json:"events"`
	ToolCalls   int `json:"tool_calls"`
	ToolErrors  int `json:"tool_errors"`
	Delegates   int `json:"delegates"`
	Evaluations int `json:"evaluations"`
	Errors      int `json:"errors"`
}

func (u *UseCase) getTaskTrace(ctx context.Context, a args) (string, error) {
	id := uint64(a.integer("task_id", 0, 0, 0))
	if id == 0 {
		return "", fmt.Errorf("task_id 必填")
	}
	limit := a.integer("limit", 200, 1, 1000)
	maxChars := a.integer("max_chars", 600, 100, 4000)
	only := map[string]bool{}
	for _, t := range a.strs("types") {
		only[strings.TrimSpace(t)] = true
	}

	events, err := u.tasks.TaskEvents(ctx, id, limit)
	if err != nil {
		return "", fmt.Errorf("查询任务链路失败: %w", err)
	}
	stat := traceStat{}
	items := make([]map[string]any, 0, len(events))
	seq := 0
	for _, e := range events {
		stat.Events++
		payload := e.Payload
		var obj map[string]any
		_ = json.Unmarshal([]byte(payload), &obj)
		switch e.Type {
		case agentfactory.EventToolCall:
			stat.ToolCalls++
		case agentfactory.EventToolResult:
			if b, ok := obj["is_error"].(bool); ok && b {
				stat.ToolErrors++
			}
		case agentfactory.EventDelegate:
			stat.Delegates++
		case agentfactory.EventEvaluate:
			stat.Evaluations++
		case agentfactory.EventError:
			stat.Errors++
		}
		if len(only) > 0 && !only[e.Type] {
			continue
		}
		seq++
		item := map[string]any{
			"seq":  seq,
			"type": e.Type,
			"at":   ts(e.CreatedAt),
		}
		if t := intFromAny(obj["turn"]); t > 0 {
			item["turn"] = t
		}
		// payload 统一返回对象：超长字符串字段逐个截断（保持结构可解析，避免对象/字符串类型来回变）
		if obj == nil {
			item["payload"] = map[string]any{"raw": clip(payload, maxChars)}
			item["truncated"] = len([]rune(payload)) > maxChars
		} else {
			clipped := clipJSON(obj, maxChars)
			item["payload"] = clipped
			if len([]rune(payload)) > maxChars {
				item["truncated"] = true
			}
		}
		items = append(items, item)
	}
	return encode(map[string]any{
		"task_id": id,
		"count":   len(items),
		"stat":    stat,
		"events":  items,
		"hint":    "多个 Agent 协作时，delegate 事件里的 child_task_id 可用 get_task_trace 继续展开",
	})
}
