package agentfactory

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Task 一次 Agent 执行（异步 worker 的基本单位）
type Task struct {
	ID         uint64 `json:"id"`
	AgentDefID uint64 `json:"agent_def_id"`
	AgentKey   string `json:"agent_key"`
	// Title 输入摘要（列表展示）
	Title string `json:"title"`
	// Input 用户输入
	Input string `json:"input"`
	// Status: pending | running | succeeded | failed | canceled
	Status string `json:"status"`
	// Progress 0~100
	Progress int    `json:"progress"`
	Result   string `json:"result"`
	ErrorMsg string `json:"error_msg"`
	// ParentTaskID 父任务（多 Agent 协作的链路树；0 = 根任务）
	ParentTaskID uint64 `json:"parent_task_id"`
	// Depth 委派深度（根=0）
	Depth int `json:"depth"`
	// ConvID 来源会话（会话 Chat 编排调用 Agent 时写入；空 = 控制台/独立任务）
	ConvID string `json:"conv_id"`
	// UserID 归属用户（隔离键）：由提交时的请求身份写入，跨用户不可见/不可操作
	UserID string `json:"user_id"`
	// TenantID 归属租户（比用户更外层的隔离键）：跨租户即使用户名相同也互不可见
	TenantID string `json:"tenant_id"`

	// SnapshotID 提交时钉住的配置快照（0 = 无快照，执行时回退当前定义）。
	// 执行期按它加载 Prompt/能力/模型，定义改动不影响已提交的任务。
	SnapshotID uint64 `json:"snapshot_id"`
	// DelegatedCaps 委派上下文：子任务的有效能力集（nil = 未受限）。
	// 非 nil 时执行期只认这份清单，父级能力边界不会被委派绕过。
	DelegatedCaps []string `json:"delegated_caps,omitempty"`

	// Attempt 已认领次数（含当前这次）：租约过期重排、重试上限的判定依据
	Attempt int `json:"attempt"`
	// MaxAttempts 业务失败重试上限（0 = 不重试；>1 时业务失败进 retry_wait）
	MaxAttempts int `json:"max_attempts"`
	// LeaseOwner 持有执行租约的执行体 key（空 = 无租约，兼容单机/测试态）
	LeaseOwner string `json:"lease_owner"`
	// LeaseExpiresAt 租约到期时间：执行期间自动续租，过期由清扫协程收回
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
	// DeadlineAt 执行截止时间：认领时按 Options.TaskTimeout 计算，超时落 timeout
	DeadlineAt time.Time `json:"deadline_at"`
	// NextAttemptAt 重试等待到期时间（status=retry_wait 时有效）
	NextAttemptAt time.Time `json:"next_attempt_at"`
	// DeadLetterReason 死信原因：重试次数用尽仍无法完成时写入，任务已归档可检索
	DeadLetterReason string `json:"dead_letter_reason"`
	// TraceID 执行链路的 Trace（OpenTelemetry）：任务详情页据此拉 span 树。
	// 内存 trace 被淘汰后这个 ID 仍能定位到 collector 里的历史链路。
	TraceID string `json:"trace_id,omitempty"`

	CreatedAt  time.Time `json:"created_at"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	// Archived 是否已归档到任务历史表（agent_task_history）：
	// 任务池只存 pending/running，终态任务落历史表，此处由仓储按来源表标注
	Archived bool `json:"archived"`
}

// TaskEvent 任务事件（trace 链路检索单元）
type TaskEvent struct {
	ID     uint64 `json:"id"`
	TaskID uint64 `json:"task_id"`
	Turn   int    `json:"turn"`
	Type   string `json:"type"`
	// Payload JSON 字符串
	Payload   string    `json:"payload"`
	CreatedAt time.Time `json:"created_at"`
}

// TaskCheckpoint 步骤级快照：每个"步骤边界"（计划步骤 / 波次 / 辩论轮次 / 工具循环轮 /
// 审批挂起点）写一条，任务恢复时取 seq 最大的一条回放 RunState。
// 只有多步图（plan_execute / orchestrator / workflow / debate / blackboard）与
// 开了人工审批的 Agent 才写，react 等单循环图不写（重放代价低于落盘代价）。
type TaskCheckpoint struct {
	ID     uint64 `json:"id"`
	TaskID uint64 `json:"task_id"`
	// Seq 任务内递增序号（恢复时取最大）
	Seq       int    `json:"seq"`
	GraphType string `json:"graph_type"`
	// Cursor 恢复点描述（JSON）：{"kind":"plan_step|wave|round|loop|approval","index":n,"ability":""}
	Cursor string `json:"cursor"`
	// State RunState JSON（执行状态即真相）
	State string `json:"state"`
	// Tokens 落盘时已消耗 token（记账观测用）
	Tokens    int64     `json:"tokens"`
	CreatedAt time.Time `json:"created_at"`
}

// TaskFilter 任务列表过滤
type TaskFilter struct {
	AgentDefID uint64
	AgentKey   string
	Status     string
	Keyword    string
	// ParentTaskID >0 时只列出该父任务的直接子任务
	ParentTaskID uint64
	// RootOnly 只列出根任务（parent_task_id = 0）；任务中心列表用，
	// 子任务通过链路详情中的委派事件进入
	RootOnly bool
	// ConvID 按来源会话 ID 过滤（会话链路查询该会话编排产生的任务）
	ConvID string
	// TenantID 归属租户过滤（空 = 不过滤，仅内部链路/运维查询使用）
	TenantID string
	// UserID 归属用户过滤（空 = 不过滤，仅内部链路/运维查询使用）
	UserID string
	Limit  int
}

// TaskInput 提交任务的入参
type TaskInput struct {
	AgentDefID uint64 `json:"agent_def_id"`
	AgentKey   string `json:"agent_key"`
	Input      string `json:"input"`
	// ParentTaskID 由内部委派时填写，对外提交恒为 0
	ParentTaskID uint64 `json:"-"`
	// ConvID 来源会话 ID（会话编排调用 Agent 时填写，任务链路与会话链路共用）
	ConvID string `json:"-"`
	// MaxAttempts 业务失败重试上限（0 = 不重试；基础设施故障另按 Options.MaxAttempts 判定）
	MaxAttempts int `json:"max_attempts"`
}

// Normalize 校验任务入参
func (in *TaskInput) Normalize() error {
	in.AgentKey = strings.TrimSpace(strings.ToLower(in.AgentKey))
	in.Input = strings.TrimSpace(in.Input)
	if in.AgentDefID == 0 && in.AgentKey == "" {
		return fmt.Errorf("%w: agent_def_id 与 agent_key 至少填一个", ErrInvalidTask)
	}
	if in.Input == "" {
		return fmt.Errorf("%w: 输入内容必填", ErrInvalidTask)
	}
	if utf8.RuneCountInString(in.Input) > 8000 {
		return fmt.Errorf("%w: 输入内容过长（≤8000 字）", ErrInvalidTask)
	}
	if in.MaxAttempts < 0 || in.MaxAttempts > MaxAttemptsLimit {
		return fmt.Errorf("%w: max_attempts 取值范围 0~%d", ErrInvalidTask, MaxAttemptsLimit)
	}
	return nil
}

// MaxAttemptsLimit 重试上限硬顶：防止调用方写个 1000 次把队列打成雪崩
const MaxAttemptsLimit = 10

type Stats struct {
	Agents        int64 `json:"agents"`
	EnabledAgents int64 `json:"enabled_agents"`
	LLMBorn       int64 `json:"llm_born"`
	Sandboxed     int64 `json:"sandboxed"`
	Vectorized    int64 `json:"vectorized"`
	Tasks         int64 `json:"tasks"`
	Pending       int64 `json:"pending"`
	Running       int64 `json:"running"`
	RetryWait     int64 `json:"retry_wait"`
	Succeeded     int64 `json:"succeeded"`
	Failed        int64 `json:"failed"`
	Canceled      int64 `json:"canceled"`
	Timeout       int64 `json:"timeout"`
	Capabilities  int64 `json:"capabilities"`
}
