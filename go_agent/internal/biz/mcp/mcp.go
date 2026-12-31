package mcp

// UseCase MCP 管理用例：服务 CRUD、连接/断开、工具同步、语义召回、工具调用。
//
// 同步链路：tools/list → MySQL upsert → embedding → Milvus → Redis。
// 任何一步失败都保留已完成的部分，并在返回值里给出可读原因：
// 数据库写成功但向量化失败，工具照样能在列表里看到（vectorized=false）。

import (
	"fmt"
	"sync"

	"go_agent/internal/biz/history"
)

const (
	// defaultTopK 语义召回默认条数
	defaultTopK = 8
	// maxTopK 召回上限（避免前端传大数字打爆向量库）
	maxTopK = 50
	// defaultListLimit 列表默认条数
	defaultListLimit = 200
	// maxToolNameLen unique_name 字段上限
	maxToolNameLen = 256
)

// UseCase MCP 用例
type UseCase struct {
	repo  Repo
	vec   VectorStore
	cache Cache
	emb   Embedder
	mgr   *Manager
	// proxy Swagger/OpenAPI 代理引擎（transport=proxy）
	proxy *proxyEngine
	// hist 统一操作历史（MCP 调用记录，可为 nil：不记录）
	hist history.Recorder
	// access 服务级资源访问控制（可为 nil：不启用，兼容平台内置/旧数据）
	access ServerAccess

	// clientOpts 运行时 http.Client 覆盖项（内存态，不落库）
	optMu      sync.RWMutex
	clientOpts map[uint64]ClientOptions

	vecMu   sync.Mutex
	vecInit bool
}

// New 创建用例
func New(repo Repo, vec VectorStore, cache Cache, dialer Dialer, clients ClientProvider, emb Embedder, hist history.Recorder) (*UseCase, error) {
	if repo == nil || vec == nil || cache == nil || dialer == nil || emb == nil {
		return nil, fmt.Errorf("MCP 用例初始化失败: 依赖缺失")
	}
	return &UseCase{
		repo:       repo,
		vec:        vec,
		cache:      cache,
		emb:        emb,
		mgr:        NewManager(dialer, clients),
		proxy:      newProxyEngine(),
		hist:       hist,
		clientOpts: make(map[uint64]ClientOptions),
	}, nil
}

// Manager 暴露管理器（进程退出时由 main 调用 CloseAll）
func (u *UseCase) Manager() *Manager { return u.mgr }

// —— 服务 ——

// —— 工具同步 ——

// —— 召回与调用 ——

// —— 内部工具 ——
