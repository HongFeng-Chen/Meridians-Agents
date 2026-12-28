package models

import (
	"time"

	"gorm.io/gorm"
)

// MCPServerPO MCP 服务配置表映射（mcp_servers）。
//
// 只存配置：http 模式的 endpoint 与鉴权 header 模板、stdio 模式的命令行与 env。
// http.Client 本身不落库——超时/代理/TLS/连接池属于运行时属性，
// 由 biz 层 MCPManager 按实例注入（见 internal/biz/mcp/manager.go）。
type MCPServerPO struct {
	ID          uint64 `gorm:"primaryKey;autoIncrement" json:"id"`
	Name        string `gorm:"column:name;size:128;not null;uniqueIndex:uk_mcp_servers_name" json:"name"`
	Namespace   string `gorm:"column:namespace;size:128;not null;default:'default';index:idx_mcp_servers_namespace" json:"namespace"`
	Transport   string `gorm:"column:transport;size:32;not null" json:"transport"` // stdio | http
	Enabled     bool   `gorm:"column:is_enabled;not null;default:true;index:idx_mcp_servers_enabled" json:"is_enabled"`
	Description string `gorm:"column:description;size:512;not null;default:''" json:"description"`

	// HTTP 模式（transport=http 生效）
	Endpoint string `gorm:"column:endpoint;size:512;not null;default:''" json:"endpoint"`
	Headers  string `gorm:"column:headers;type:json" json:"headers"` // map[string]string，支持 ${ENV} 占位

	// Stdio 模式（transport=stdio 生效）
	Command string `gorm:"column:command;size:256;not null;default:''" json:"command"`
	Args    string `gorm:"column:args;type:json" json:"args"` // []string
	Env     string `gorm:"column:env;type:json" json:"env"`   // map[string]string

	// Proxy 模式（transport=proxy 生效）：Swagger/OpenAPI 导入配置 JSON
	// 结构见 biz/mcp.ProxySpec（spec 来源 / 鉴权方案 / 请求方案 / 解析快照）
	ProxyConfig string `gorm:"column:proxy_config;type:mediumtext" json:"proxy_config"`

	// 健康检查间隔（秒），<=0 表示不主动探活
	HealthCheckInterval int64 `gorm:"column:health_check_interval;not null;default:30" json:"health_check_interval"`

	// 归属与租户：用于「默认创建者可用 + 同租户共享」的资源级授权。
	// 历史行默认 default/public（未登记资源按兼容放行，见 biz/mcp/access.go）。
	OwnerID  string `gorm:"column:owner_id;size:128;not null;default:'default';index:idx_mcp_servers_owner" json:"owner_id"`
	TenantID string `gorm:"column:tenant_id;size:128;not null;default:'public';index:idx_mcp_servers_tenant" json:"tenant_id"`

	CreatedAt time.Time      `gorm:"column:created_at;not null" json:"created_at"`
	UpdatedAt time.Time      `gorm:"column:updated_at;not null" json:"updated_at"`
	DeletedAt gorm.DeletedAt `gorm:"column:deleted_at;index:idx_mcp_servers_deleted" json:"-"`
}

// TableName 表名
func (MCPServerPO) TableName() string { return "mcp_servers" }

// ToolPO 工具表映射（tools）：MCP 服务 tools/list 的落地形态。
//
// 与 mcp_servers 一对多；UniqueName = namespace + "__" + tool_name，跨服务消歧。
// InputSchema/OutputSchema 存 JSON 原文（不解析成结构体：各家 schema 差异大，
// 原样透传给前端与调用方最安全）。
type ToolPO struct {
	ID           uint64 `gorm:"primaryKey;autoIncrement" json:"id"`
	MCPServerID  uint64 `gorm:"column:mcp_server_id;not null;index:idx_tools_server" json:"mcp_server_id"`
	ToolName     string `gorm:"column:tool_name;size:128;not null;index:idx_tools_tool_name" json:"tool_name"`
	UniqueName   string `gorm:"column:unique_name;size:256;not null;uniqueIndex:uk_tools_unique_name" json:"unique_name"`
	DisplayName  string `gorm:"column:display_name;size:191;not null;default:''" json:"display_name"`
	Description  string `gorm:"column:description;type:text" json:"description"`
	InputSchema  string `gorm:"column:input_schema;type:mediumtext" json:"input_schema"`
	OutputSchema string `gorm:"column:output_schema;type:mediumtext" json:"output_schema"`
	Examples     string `gorm:"column:examples;type:text" json:"examples"` // []string，参与 embedding
	Tags         string `gorm:"column:tags;type:text" json:"tags"`         // []string，参与 embedding
	Enabled      bool   `gorm:"column:is_enabled;not null;default:true;index:idx_tools_enabled" json:"is_enabled"`
	// Vectorized 向量是否已写入 Milvus（embedding 失败时为 false，可单独重试）
	Vectorized bool   `gorm:"column:vectorized;not null;default:false;index:idx_tools_vectorized" json:"vectorized"`
	Version    string `gorm:"column:version;size:64;not null;default:''" json:"version"`
	// Route 代理工具到 HTTP 请求的映射（JSON：method/path/params/body_type），
	// 只有 transport=proxy 服务下的工具有值；MCP 原生工具为空。
	Route string `gorm:"column:route;type:text" json:"route"`

	// 幂等设置：任务重试时是否需要保证幂等。
	// true：任务重试再次调用同一工具时先查 mcp_call_records，成功过直接回放结果；
	// false：不查记录，每次照常执行。默认 true（保持历史行为）。
	Idempotent bool `gorm:"column:idempotent;not null;default:true" json:"idempotent"`
	// 审核设置：Agent 自动调用时是否需要人工审核。
	RequireApproval bool `gorm:"column:require_approval;not null;default:false" json:"require_approval"`
	// Approvers 审核人用户名列表（JSON 数组）；为空时按默认规则（请求人 / 管理员）。
	Approvers string `gorm:"column:approvers;type:text" json:"approvers"`

	CreatedAt time.Time      `gorm:"column:created_at;not null" json:"created_at"`
	UpdatedAt time.Time      `gorm:"column:updated_at;not null" json:"updated_at"`
	DeletedAt gorm.DeletedAt `gorm:"column:deleted_at;index:idx_tools_deleted" json:"-"`
}

// TableName 表名
func (ToolPO) TableName() string { return "tools" }

// McpCallRecordPO mcp_call_records：工具调用的幂等记录（表结构见 biz/mcp/idem.go 的语义注释）。
//
// 只存「成功执行过」的调用：命中即回放 result_json，不再真正调用工具，
// 这是任务重试链路防重复副作用的最后防线。
type McpCallRecordPO struct {
	ID uint64 `gorm:"primaryKey;autoIncrement" json:"id"`
	// IdemKey 幂等键（task:<id>:turn:<n>:<tool>:<args 摘要>），唯一
	IdemKey string `gorm:"column:idem_key;size:190;not null;uniqueIndex:uk_mcp_call_records_key" json:"idem_key"`
	TaskID  uint64 `gorm:"column:task_id;not null;default:0;index:idx_mcp_call_records_task" json:"task_id"`
	// ToolName 工具唯一名（观测用，key 里也有，这里冗余一份便于按工具排查）
	ToolName string `gorm:"column:tool_name;size:256;not null" json:"tool_name"`
	// ArgsHash 参数摘要（sha256 前 16 位）
	ArgsHash string `gorm:"column:args_hash;size:64;not null" json:"args_hash"`
	// OK 成功才落记录；失败调用不缓存（语义见 idem.go）
	OK     bool   `gorm:"column:ok;not null" json:"ok"`
	Result string `gorm:"column:result_json;type:mediumtext" json:"result"`
	// TenantID 租户（观测用；key 含全局唯一的 task_id，本身不会跨租户撞键）
	TenantID  string    `gorm:"column:tenant_id;size:128;not null;default:'public'" json:"tenant_id"`
	CreatedAt time.Time `gorm:"column:created_at;not null" json:"created_at"`
}

// TableName 表名
func (McpCallRecordPO) TableName() string { return "mcp_call_records" }
