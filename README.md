# Meridians · 经纬

**Go 实现的一体化智能体平台** —— 给知识定坐标，给智能体定分寸。

经线是检索（RAG 混合召回 + GraphRAG 图谱推理），纬线是执行（Agent 工厂 + 提示词工程 + 评测 Harness），交叉处就是每个 Agent 的坐标：Agent 是**数据不是代码**，提示词版本化后可被 LLM 打分与优化，评测结果再回写进版本历史。

仓库由三部分组成：`go_agent/`（Go 后端单体，proto-first，HTTP + gRPC 同源）、`frontend/`（React 管理控制台，含 16 个功能页）、根目录 `docker-compose.yml`（基础设施与可选全栈编排）。同级目录 [`../k8s-mcp`](../k8s-mcp) 是配套的 Kubernetes MCP Server。

`Go 1.26` · `Kratos v3` · `MySQL 8.4` · `Redis` · `Milvus` · `React 19` · `Vite 6` · `MIT License`

**在线文档：<https://ai.meridians.com.cn>**

---

## 仓库结构

| 路径 | 说明 |
| --- | --- |
| [`go_agent/`](./go_agent) | 后端单体（Go · Kratos v3）：RAG + GraphRAG 双知识线、Agent 工厂（13 种执行图）、提示词工程、评测 Harness、技能运行时、MCP / AI 平台接入、知识空间与资源级授权、成本与链路观测。完整文档见 [`go_agent/README.md`](./go_agent/README.md) |
| [`frontend/`](./frontend) | 管理控制台（React 19 · Vite 6 · 纯静态）：仪表盘、实时库（知识统计 / 知识空间 / 检索问答 / 召回历史）、提示词工程、记忆系统、模型数据源、媒体生成、技能管理、MCP 服务与工具、AI 平台、Agent 工厂、评测中心、任务中心、成本看板、会话与辩论、租户管理、用户管理。详见 [`frontend/README.md`](./frontend/README.md) |
| [`docker-compose.yml`](./docker-compose.yml) | 本地依赖编排：etcd / MinIO / Milvus / MySQL / Redis（默认），`embed` profile 可选 Ollama；`go_agent` 与 `web` 服务已写好但默认注释，按需取消注释即可全容器启动 |
| [`.github/workflows/ci.yml`](./.github/workflows/ci.yml) | CI：后端 gofmt / go vet / go test / go build，前端 `npm ci` + 构建 + SDK 契约测试 |
| [`../k8s-mcp`](../k8s-mcp) | 配套服务：Kubernetes MCP Server（只读默认 + 变更审计），通过「MCP 服务与工具」页接入 |

---

## 核心能力

### 知识与检索（RAG + GraphRAG）

- **一篇文档、两种索引**：`mode = rag | graph | both`，同一批文档可同时写入向量集合与图谱集合，互不影响、可并行摄取
- **三层知识作用域**：`system`（平台通用）/ `tenant`（租户共享）/ `user`（个人私有），检索白名单与图谱召回边界跟随作用域
- **知识空间（V2）**：树形空间（平台 / 租户 / 部门 / 个人，最多 8 层），继承三态 `inherit / restricted / isolated`，显式共享优先于作用域；空间树支持拖拽排序、整棵移动、成环拒绝
- **混合检索**：Dense（HNSW）+ BM25 稀疏双路召回，RRF 融合，可选精排（Cohere / 百炼协议，失败静默降级）
- **入库体验**：PDF 双引擎解析、在线 URL 导入、checksum 幂等去重、步骤级进度轮询、原文落库（`rag_doc_texts`）
- **部分成功降级**：双索引时向量成功、图谱失败 → 保留向量并降级为 `rag`，之后可一键「补图谱 / 补向量」（幂等索引同步）
- **文档详情**：原文分块 + 图谱实体/关系双视图；更新文档先写新版本再删旧版本，图谱旧引用先摘后写

### Agent 工厂

- **定义即数据**：角色、能力白名单、执行图、DAG 编排均落库，支持向量语义召回与 LLM 元编程创建（配额护栏、意图推导自动补齐定时 / 多 Agent 语义）
- **13 种执行图**：`react` / `plan_execute` / `reflexion` / `router` / `self_ask` / `function_call` / `state_machine` / `orchestrator` / `hierarchical` / `debate` / `blackboard` / `simple` / `auto`；`auto` 与多 Agent 空成员时可运行时自动组建成员；另有 DAG Flow 工作流编排
- **能力强制授权**：能力白名单在调用分发处强制校验（不只是提示词约束），覆盖 `agent:` / `mcp:` / `skill:` / `llm:`（媒体生成）/ `factory`（元编程）
- **执行可靠性（V2）**：多副本 worker 租约与心跳、任务状态机 CAS 迁移、工具调用幂等回放、Agent 配置快照（只增不改）、运行时二次授权、多级委派能力收紧、失败退避与死信；优雅停机先排空再退出
- **审批闸门**：高危 MCP 工具 / 挂起续跑按「能力 + 参数哈希 + 策略版本」审批，支持四眼原则与断点续跑（步骤/节点级 checkpoint）

### 提示词工程与评测闭环

- 提示词模板版本化（只增不改）：发布即生效、激活 / 回滚 / 重置、渲染预览；内置模板启动自动补齐且不覆盖线上修改
- Prompt Studio：LLM 五维打分、按需求生成、一键优化（改后稿 + 改动说明 + 前后分）
- **评测 Harness**：用例集 → 异步运行（并发池、单例超时、心跳与失联回收）→ 7 类断言（含 LLM Judge）→ 加权得分报告；运行绑定快照与数据集版本（可复现），得分可回写提示词版本历史

### 技能与技能运行时

- 技能安装 / 启停 / 卸载、技能市场搜索下载、从 URL 安装技能包（zip / SKILL.md / JSON）、启用技能落盘
- 三种执行模式：`local`（SKILL.md 进上下文）/ `remote`（调度 Worker 同步执行）/ `async`（入队，凭 execution_id 轮询）
- Worker 注册与心跳、加权最小负载调度、连续失败熔断、执行账本（`skill_executions`）、MySQL `SKIP LOCKED` 租约派发、幂等键回放；Worker 协议语言无关，参考实现见 `examples/skill-worker-python`

### MCP 与外部平台

- MCP 服务管理（stdio / Streamable HTTP）、工具同步与语义召回、热点缓存；凭证读接口脱敏、写回掩码保持原值
- 工具风险分级与高危调用审批；出站访问统一 SSRF 策略（主机白名单、解析后 IP 校验、重定向逐跳校验）
- 平台内置只读 MCP 端点 `/mcp/platform`（任务 / 会话 / 链路 / 操作历史，仅本机回环）
- 外部 AI 平台（千问 / 阿里云百炼）：平台登记、目录搜索、MCP 一键接入（失败回滚）、按 `mcpCode` 直接接入

### 资源共享、多租户与安全

- **资源级共享**：Agent / MCP 服务 / 技能带归属人与租户，默认仅归属人可见；可共享给同租户用户（授予 read + execute），跨租户授予被成员名册校验拒绝；MCP 工具继承服务授权，技能重装保留归属
- **统一资源授权模型**：默认拒绝、显式 deny 优先、跨租户硬隔离、空间继承、版本不可覆盖（`/api/v2/resources*`）
- **认证与身份**：本地 bcrypt 登录 + LDAP/AD、HS256 JWT、静态令牌、API Key、JWKS / OIDC / Token Introspection 统一归一化为 `Principal`
- **角色矩阵**：`platform_admin` / `tenant_admin` / `developer` / `operator` / `auditor` / `user`，管理面写操作统一走权限点校验；授权判定与管理面变更落审计事件
- **网关护栏**：默认仅监听回环；认证关闭 + 对外监听拒绝启动；按「租户 × 路由」限流；任务级 token / 调用次数 / 并行度预算
- **附件与媒体访问控制**：`/api/files/` 走路径签名或令牌，存储裸地址、读取时现签

### 媒体生成、记忆与对话

- **媒体生成**：文生图 / 图生图 / 视频生成统一接入（OpenAI 兼容 / SiliconFlow / Ark 等适配），异步视频任务后台轮询，厂商产物转存本地；Agent 可通过 `llm:image` / `llm:video` / `llm:video_status` 调用
- **记忆系统**：Redis 短期会话 + MySQL / Milvus 长期记忆 + 记忆图谱（与 RAG 共用图集合）
- **会话**：多轮对话内自主编排（Agent / MCP 工具委派 + 记忆 / RAG / GraphRAG 上下文召回），支持多角色辩论（暂停 / 恢复 / 叫停 / 动态增删角色 / 中立汇总）与聊天附件

### 可观测与成本

- **一次执行一条 Trace**：span 覆盖 `task / llm / mcp / skill / rag / graphrag`，进程内环形缓冲 + 可选 OTLP/gRPC 导出
- **成本自动记账**：每次 LLM 调用 = 一条 span = 一条 `usage_records`，归属支持 `task_id` 与 `ref`（如评测运行）双键
- **成本看板**：按天 / Agent / 模型 / 来源 / 任务 / 归属聚合
- **运维端点**：`/healthz`（依赖就绪探针）、`/metrics`（Prometheus 文本）、`/api/v2/workers`、`/api/v2/tasks/leases`、`/api/v2/tasks/dead-letters`、`/api/v2/traces`

---

## 架构

```text
api/*/v1 (proto) ──► internal/service ──► internal/biz ──► internal/data
  HTTP + gRPC       参数校验 / 映射       用例 / 领域模型       MySQL · Redis · Milvus · MCP · Worker
```

- `biz` 层只依赖接口（`ports.go`），不 import `internal/data`；装配由 wire 完成（`biz.go` / `data.go`）
- REST 路由由 proto 的 `google.api.http` 注解生成，`make api` 同时产出 Go 代码与 `api/openapi.yaml`，前端 SDK 由 OpenAPI 自动生成
- 例外：`/api/v2/**`（知识空间、资源授权、共享、用量、任务运维、链路、快照）目前为 `internal/server/v2.go` 手写路由；平台 MCP 端点 `/mcp/platform` 为非 REST 协议端点

| 模块（`internal/biz`） | 职责 |
| --- | --- |
| `rag`（含 `graphrag`） | 文档入库、混合检索问答、图谱构建与召回、知识空间白名单、索引同步 |
| `agentfactory` | Agent 定义、执行图、任务执行、租约与重试、审批、快照、委派收紧、自动编排、媒体能力 |
| `harness` | 评测用例集、异步运行、断言与 LLM Judge、失联回收 |
| `skill` | 技能安装与管理、技能市场、运行时（Worker 调度 / 执行账本 / 异步派发） |
| `mcp` / `platformmcp` | MCP 服务与工具生命周期、调用管线、内置只读工具 |
| `llm` | 多数据源管理、场景路由、故障切换、媒体生成、调用历史、成本记账 |
| `conversation` / `memory` | 会话与辩论、附件；短期 / 长期 / 图谱记忆 |
| `prompt` | 模板版本化、渲染、Prompt Studio |
| `space` / `resource` / `usage` | 知识空间树与继承、统一资源授权、用量与成本聚合 |
| `authn` / `org` / `audit` | 登录（本地 + LDAP/AD）、租户与成员名册、审计事件 |
| `history` / `aiplatform` | 统一操作历史；外部 AI 平台接入 |

---

## 快速开始

前置：Docker（推荐）、Go 1.26+、Node.js 18+。

### 方式一：基础设施容器 + 本地开发（推荐）

```bash
# 1. 启动依赖（etcd / MinIO / Milvus / MySQL / Redis），全部 healthy 后继续
docker compose up -d

# 可选：本地 embedding（默认 Ollama bge-m3）
docker compose --profile embed up -d ollama
docker compose exec ollama ollama pull bge-m3

# 2. 后端（新终端）—— 默认监听 127.0.0.1:8000（HTTP）/ 127.0.0.1:9000（gRPC）
cd go_agent
go run ./cmd/go_agent -conf ./configs
# 健康检查：curl http://127.0.0.1:8000/api/health

# 3. 前端（新终端）—— http://localhost:5173，/api 代理到 :8000
cd frontend
npm install
npm run dev
```

> 后端启动硬依赖 MySQL / Redis / Milvus，任一不可达会直接退出并给出排查提示；LLM / Embedding 未配置也能启动，只是相关能力不可用。首次启动自动建表（`DB_AUTO_MIGRATE=true`）。

### 方式二：全容器化

取消根目录 `docker-compose.yml` 中 `go_agent` 与 `web` 两个服务的注释后：

```bash
docker compose up -d --build
# 控制台入口 http://localhost:8080，后端健康检查 http://localhost:8000/api/health
```

### 对外暴露前先开启认证

默认认证关闭且只监听回环地址；若监听 `0.0.0.0`，必须同时开启认证（否则拒绝启动）：

```bash
export AUTH_ENABLED=true
export AUTH_JWT_SECRET="$(openssl rand -hex 32)"
export HTTP_ADDR=0.0.0.0:8000 GRPC_ADDR=0.0.0.0:9000
# 需要用户名密码 / LDAP 登录时再加：AUTH_LOGIN_ENABLED=true
cd go_agent && go run ./cmd/go_agent -conf ./configs
```

全部环境变量、配置段（搜索 / 图谱 / 记忆 / 技能 / Agent 工厂 / 安全与预算）、安全边界与运维手册见 [`go_agent/README.md`](./go_agent/README.md)。

---

## 开发与质量

```bash
cd go_agent
make init        # 安装 buf / wire / protoc 插件等生成器（首次）
make api         # proto → pb.go / grpc / http / openapi.yaml（含 multipart 契约补丁）
make check       # 校验生成路由与 openapi.yaml 一致、静态路径顺序正确
make sdk         # 由 openapi.yaml 重新生成前端 SDK 并自检
go test ./...    # 全量单元测试
```

前端：

```bash
cd frontend
npm run gen:sdk      # 生成 src/api/generated/
npm run test:sdk     # SDK 契约自检
npm run smoke:pages  # 逐页冒烟（需先启动后端与 dev server）
npm run build        # 产出 dist/
```

CI（`.github/workflows/ci.yml`）对每个 PR 执行：后端 gofmt / go vet / go test ./... / go build，前端依赖安装、构建与 SDK 契约测试。

---

## 文档索引

| 文档 | 内容 |
| --- | --- |
| [`go_agent/README.md`](./go_agent/README.md) | 后端完整说明：能力细节、配置项、API 一览、开发测试、路线图 |
| [`frontend/README.md`](./frontend/README.md) | 控制台页面清单、开发约定、脚本 |
| [`go_agent/api/README.md`](./go_agent/api/README.md) | proto / OpenAPI / 前端 SDK 契约工作流与接口清单 |
| [`go_agent/docs/`](./go_agent/docs) | 分模块实现笔记：`rag.md`、`llm.md`、`memory.md`、`prompt.md`、`skill.md` |
| [`go_agent/internal/biz/HANDOVER.md`](./go_agent/internal/biz/HANDOVER.md) | 后端模块交接：三条纵贯链路、模块明细、跨模块约定、已知边界与排障 |
| [`go_agent/internal/biz/rag/DESIGN.md`](./go_agent/internal/biz/rag/DESIGN.md) · [`agentfactory/DESIGN.md`](./go_agent/internal/biz/agentfactory/DESIGN.md) · [`skill/DESIGN.md`](./go_agent/internal/biz/skill/DESIGN.md) · [`harness/设计方案.md`](./go_agent/internal/biz/harness/设计方案.md) | 核心模块设计文档 |
| [`go_agent/internal/server/MCP网关方案.md`](./go_agent/internal/server/MCP网关方案.md) | 平台内置 MCP 端点设计与实现说明 |
| [`go_agent/examples/skill-worker-python/`](./go_agent/examples/skill-worker-python) | 技能 Worker 参考实现（语言无关协议） |
| [`../k8s-mcp/README.md`](../k8s-mcp/README.md) | 配套 Kubernetes MCP Server 的接入与本地集群连通步骤 |

---

## 许可证

[MIT](./go_agent/LICENSE)
