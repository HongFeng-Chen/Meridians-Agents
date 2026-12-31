package agentfactory

// UseCase：AgentFactory 域的应用层。
//
// 装配链（wire）：MySQL Repo + Milvus VectorStore + Redis Cache + llm.Manager(Chatter)
// + embedder.EmbeddingClient(Embedder) + mcp.UseCase(ToolPort)。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// Options 运行参数（护栏默认值，见 conf data.agentfactory）
type Options struct {
	MaxAgents       int           // Agent 总数配额
	DefaultMaxTurns int           // 未指定时的执行图轮数
	WorkerCount     int           // 任务 worker 数
	LockTTL         time.Duration // 任务 Redlock 租期（到期自动续）
	ShutdownTimeout time.Duration // 优雅停机时等待执行中任务的最长时间

	// MaxParallel 并行波次并发上限（<=0 用 defaultMaxParallel）。
	// 一个 20 节点的 DAG 不会再同时拉起 20 个 Agent。
	MaxParallel int
	// BudgetTokens / BudgetCalls 单任务树（含派生子任务）的 token 与调用次数上限，
	// 0 表示不限制；超限时执行图走「预算耗尽」收敛分支。
	BudgetTokens int64
	BudgetCalls  int32

	// —— V2-P2 执行链路（执行体注册 / 租约 / 超时重试）——

	// LeaseTTL 任务执行租约有效期：执行期间按 TTL/3 自动续租，进程死亡即自然过期
	LeaseTTL time.Duration
	// HeartbeatInterval 执行体心跳间隔
	HeartbeatInterval time.Duration
	// HeartbeatTTL 心跳有效期（> 2×HeartbeatInterval，容忍漏一次心跳）
	HeartbeatTTL time.Duration
	// TaskTimeout 单任务执行截止时间，超过即落 timeout 终态
	TaskTimeout time.Duration
	// MaxAttempts 基础设施故障（执行体失联）重试上限；任务自身 max_attempts 优先
	MaxAttempts int
	// SweepInterval 清扫间隔：回收过期租约 / 超时任务 / 到期重试
	SweepInterval time.Duration
	// WorkerKey 执行体标识（空 = hostname-pid-随机后缀）
	WorkerKey string

	// MaxDelegationDepth 委派深度上限（根 = 0），0 走默认值。
	// 防止 A→B→A 这类成环链路把预算烧光；与 MaxAgents 数量配额互补。
	MaxDelegationDepth int
}

func (o *Options) fill() {
	if o.MaxAgents <= 0 {
		o.MaxAgents = 200
	}
	if o.DefaultMaxTurns <= 0 {
		o.DefaultMaxTurns = 12
	}
	if o.WorkerCount <= 0 {
		o.WorkerCount = 2
	}
	if o.LockTTL <= 0 {
		o.LockTTL = 30 * time.Second
	}
	if o.ShutdownTimeout <= 0 {
		o.ShutdownTimeout = 20 * time.Second
	}
	if o.MaxDelegationDepth <= 0 {
		o.MaxDelegationDepth = MaxDelegationDepth
	}
	if o.LeaseTTL <= 0 {
		o.LeaseTTL = 60 * time.Second
	}
	if o.HeartbeatInterval <= 0 {
		o.HeartbeatInterval = 15 * time.Second
	}
	if o.HeartbeatTTL <= 2*o.HeartbeatInterval {
		o.HeartbeatTTL = 3 * o.HeartbeatInterval
	}
	if o.TaskTimeout <= 0 {
		o.TaskTimeout = 30 * time.Minute
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.SweepInterval <= 0 {
		o.SweepInterval = 20 * time.Second
	}
}

// UseCase AgentFactory 用例
type UseCase struct {
	repo  Repo
	vec   VectorStore
	cache Cache
	lock  TaskLock
	chat  Chatter
	emb   Embedder
	tools ToolPort
	// media 媒体生成端口（可为 nil：最小部署未装配，llm:image/llm:video 调用报明确错误）
	media   MediaPort
	prompts PromptSaver // 可为 nil：LLM 创建 Agent 时沉淀角色提示词到提示词工程
	// authz 运行时二次授权（可为 nil：单测 / 未接线的部署不做资源级判权）
	authz   ResourceAuthorizer
	catalog *Catalog
	opt     Options
	// workers 执行体注册表（可为 nil：单机/测试态退化为「无注册表」，
	// 此时租约仍写库、仍能被清扫，只是看不到实例维度的心跳）
	workers WorkerRepo
	// leaseOwner 本进程的执行体标识：任务认领时写入 lease_owner
	leaseOwner string
	// workerStarted 本进程启动时间（注册表展示）
	workerStarted time.Time

	baseCtx context.Context // Recorder 落事件用（生命周期 = 进程）

	// worker 池
	wg        sync.WaitGroup // 全部后台协程（worker + 调度器），随 ctx 取消退出
	workerWG  sync.WaitGroup // 仅 worker，用于优雅停机时判断「执行中的任务已结束」
	workerCtx context.Context
	stopFn    context.CancelFunc

	// 优雅停机：draining 置位后不再领取新任务，drainCh 唤醒阻塞在取任务上的 worker
	draining  atomic.Bool
	drainOnce sync.Once
	drainCh   chan struct{}
	inFlight  atomic.Int64 // 正在执行的任务数（仅用于停机日志）
	stopOnce  sync.Once

	// 运行中任务的取消句柄（CancelTask 用）
	runMu   sync.Mutex
	cancels map[uint64]context.CancelFunc

	vecMu   sync.Mutex
	vecInit bool
}

// New 构造用例（不含执行体注册表：单机 / 测试态；媒体生成未装配）
func New(repo Repo, vec VectorStore, cache Cache, lock TaskLock, chat Chatter, emb Embedder, tools ToolPort, skills SkillPort, prompts PromptSaver, opt Options) (*UseCase, error) {
	return NewWithWorkers(repo, vec, cache, lock, chat, emb, tools, skills, prompts, nil, nil, opt)
}

// NewWithWorkers 构造用例并注入执行体注册表（生产装配）。
// workers 为 nil 时退化为无注册表模式：任务租约照常写库、失联任务照常能被清扫，
// 只是实例心跳不可见（本进程回收自己遗留的 running 依然生效）。
// media 为 nil 时（最小部署未装配媒体生成）媒体能力仍可见，调用时报明确错误。
func NewWithWorkers(repo Repo, vec VectorStore, cache Cache, lock TaskLock, chat Chatter, emb Embedder, tools ToolPort, skills SkillPort, prompts PromptSaver, media MediaPort, workers WorkerRepo, opt Options) (*UseCase, error) {
	if repo == nil || vec == nil || cache == nil || emb == nil {
		return nil, fmt.Errorf("AgentFactory 用例初始化失败: 依赖缺失")
	}
	opt.fill()
	owner := strings.TrimSpace(opt.WorkerKey)
	if owner == "" {
		owner = newWorkerKey()
	}
	u := &UseCase{
		repo:          repo,
		vec:           vec,
		cache:         cache,
		lock:          lock,
		chat:          chat,
		emb:           emb,
		tools:         tools,
		media:         media,
		prompts:       prompts,
		opt:           opt,
		workers:       workers,
		leaseOwner:    owner,
		workerStarted: time.Now(),
		baseCtx:       context.Background(),
		cancels:       make(map[uint64]context.CancelFunc),
		drainCh:       make(chan struct{}),
	}
	u.catalog = NewCatalog(tools, func(ctx context.Context) ([]AgentDef, error) {
		return repo.ListDefs(ctx, DefFilter{Enabled: boolPtr(true), Limit: 500})
	}, skills, media)
	return u, nil
}

func (u *UseCase) warn(msg string, kv ...any) {
	log.Warn(msg, kv...)
}

// ———— Agent 定义 CRUD ————

// ———— 语义召回（注册表） ————

// ———— 任务：提交 / 查询 / 取消 / 重试 ————

// ———— 统计 ————

// ———— 异步 worker ————
