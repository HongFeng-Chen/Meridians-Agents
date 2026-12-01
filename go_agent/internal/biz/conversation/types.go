package conversation

// 会话域：用户与平台的一次多轮对话目录。
//
// 设计要点：
//   - 会话 ID 优先复用 AgentFactory 任务 ID（会话 id = task id），
//     任务 trace 链路与会话直接互通；普通检索 / 工具会话自动生成 ID。
//   - 会话内允许调用 Agent、MCP 工具，以及 RAG / GraphRAG / Memory 检索召回；
//     每轮交互落一条消息，meta JSON 记录本轮能力调用链路，
//     各能力自身仍会写统一操作历史（op_histories）。

import (
	"strings"
	"time"

	"go_agent/internal/biz/memory"
)

// 消息角色
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// ValidRoles 全部合法角色
var ValidRoles = []string{RoleUser, RoleAssistant}

// Conversation 会话
type Conversation struct {
	ID string `json:"id"`
	// UserID 归属用户（隔离键）：非空且与当前请求身份不一致时拒绝访问
	UserID       string    `json:"user_id"`
	Title        string    `json:"title"`
	AgentKey     string    `json:"agent_key"` // 默认会话 Agent（可空）
	// LLMSource 会话级默认 LLM 数据源名（空 = 跟随全局默认链路）。
	// 只影响本会话内的对话编排调用；Agent 任务按各自定义执行，
	// 设置/切换不修改全局数据源配置。
	LLMSource    string    `json:"llm_source"`
	MessageCount int64     `json:"message_count"`
	LastMessage  string    `json:"last_message"` // 最新消息预览（截断）
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	HasDebate    bool      `json:"has_debate"` // 会话内发生过辩论（目录分组用）
	// MemorySyncedAt 已归档进记忆系统的时间（nil = 还没归档）。
	// 用户开新会话时，最近一条 MemorySyncedAt 为空的会话会被总结成长期记忆。
	MemorySyncedAt *time.Time `json:"memory_synced_at,omitempty"`
}

// Message 会话内一条消息
type Message struct {
	ID             int64        `json:"id"`
	ConversationID string       `json:"conversation_id"`
	Role           string       `json:"role"`
	Speaker        string       `json:"speaker"` // 发言者：普通会话为空；辩论为角色名 / 主持人
	Content        string       `json:"content"`
	Meta           string       `json:"meta"`                  // 能力调用链路 JSON
	TaskID         uint64       `json:"task_id"`               // 关联任务（0 = 无）
	Attachments    []Attachment `json:"attachments,omitempty"` // 消息附件（图片 / 视频）
	CreatedAt      time.Time    `json:"created_at"`
}

// Attachment 消息附件（图片 / 视频等媒体文件）。
// 文件本体存 data/uploads/{yyyymm}/，URL 走 /api/files/ 静态访问。
type Attachment struct {
	Name string `json:"name"` // 展示名（原文件名）
	URL  string `json:"url"`  // 访问地址（/api/files/...）
	MIME string `json:"mime"` // MIME 类型，如 image/png、video/mp4
	Size int64  `json:"size"` // 字节数
}

// IsImage / IsVideo 附件类型判断（按 MIME 前缀）
func (a Attachment) IsImage() bool { return strings.HasPrefix(a.MIME, "image/") }
func (a Attachment) IsVideo() bool { return strings.HasPrefix(a.MIME, "video/") }

// —— 辩论会话 ——

// 辩论状态
const (
	DebateRunning  = "running"  // 进行中
	DebatePaused   = "paused"   // 用户暂停：当前发言结束后挂起，可恢复
	DebateStopping = "stopping" // 用户已请求停止，等当前发言结束后收尾
	DebateFinished = "finished" // 正常结束（轮次满 / 共识收敛），已汇总
	DebateStopped  = "stopped"  // 被用户叫停，已汇总
)

// 结束判定规则
const (
	EndRuleRounds    = "rounds"    // 跑满轮次上限
	EndRuleConsensus = "consensus" // 每轮后由 LLM 判定是否已充分交锋/收敛，可提前结束
)

// DebateRole 辩论角色（临时自定义，不属于 Agent 定义库）
type DebateRole struct {
	Name    string `json:"name"`    // 角色名（会话内唯一）
	Persona string `json:"persona"` // 人设（背景、专业领域、性格）
	Stance  string `json:"stance"`  // 立场（支持/反对/中立评审/某方案倾向）
	Style   string `json:"style"`   // 发言风格（犀利/严谨/口语化…）
}

// Debate 一场辩论
type Debate struct {
	ID             int64        `json:"id"`
	ConversationID string       `json:"conversation_id"`
	Topic          string       `json:"topic"`
	Status         string       `json:"status"`
	Round          int          `json:"round"`
	MaxRounds      int          `json:"max_rounds"`
	EndRule        string       `json:"end_rule"`
	Roles          []DebateRole `json:"roles"`
	CreatedAt      time.Time    `json:"created_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
	FinishedAt     *time.Time   `json:"finished_at,omitempty"`
}

// Filter 会话目录查询条件
type Filter struct {
	Kw     string // 标题 / 最近消息关键词，空 = 全部
	UserID string // 归属用户过滤（空 = 不按用户过滤，仅内部任务/运维查询使用）
	Limit  int
	Offset int
}

// —— 新会话启动召回 ——

// BootstrapSourceMemory 启动上下文的唯一来源：长期记忆。
// 明确不包含历史会话消息（会话之间不串上下文），所以这里没有 session 来源。
const BootstrapSourceMemory = "long_term_memory"

// SessionBootstrap 新会话启动上下文：创建会话时主动召回用户已沉淀的长期记忆。
//
// 为什么只召回长期记忆：历史会话正文是过程性内容，直接注入会挤占窗口、
// 还会把上一个话题的细节带进新话题；而长期记忆已经是归纳过的稳定结论。
// 上次会话的内容由「会话归档」在写入侧沉淀成一条记忆，再由这里召回。
type SessionBootstrap struct {
	Memories []memory.RecalledMemory `json:"memories"`
	// Block 渲染后的提示词块（客户端展示 / 排查用）
	Block string `json:"context_block"`
	// Source 固定 long_term_memory
	Source string `json:"source"`
	// Skipped 记忆系统未装配或召回失败（不阻塞建会话）
	Skipped bool `json:"skipped"`
	// Err 失败原因（best-effort，仅排查用）
	Err string `json:"error,omitempty"`
}
