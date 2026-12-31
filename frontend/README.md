# go_agent 管理控制台 · 前端

基于 **Vite 6 + React 19** 的管理控制台，左右布局（左侧导航 + 右侧工作区），
对接同仓库上一级的 Go 后端 `../go_agent`（HTTP `:8000`，含 `/api/**` 与 `/mcp/platform`）。

无 UI 框架依赖（原生 CSS，设计令牌在 `src/styles.css` 的 `:root`），路由用 hash，刷新不丢页面。

视觉风格参考 Dify / n8n / 豆包工作台：浅色渐变底 + 大圆角软阴影卡片、Dify 式毛玻璃吸顶栏与
侧边栏（当前页软胶囊 + 左侧指示条、「新对话」渐变主按钮 `.nav-cta`）、n8n 式 hover 微交互
（卡片浮起、按钮位移、图标容器缩放）。统一细节：细滚动条、`:focus-visible` 焦点环、
页面切换淡入动画（`page-in`）。新增组件请优先用 `--radius` / `--shadow-hover` 等令牌，不要硬编码颜色。

## 页面（16 个 + 登录页）

| 分组 | 导航 | 说明 |
|------|------|------|
| 总览 | 仪表盘 | 文档 / 分块 / 实体 / 关系规模、LLM 用量趋势（按模型分色折线，输入实线 / 输出虚线）、最近任务、运行环境 |
| 知识 | 实时库 | **一个库、一篇文档、两种索引**（原「RAG 知识库 + GraphRAG 知识图谱」两目录已收敛至此，旧地址自动跳转）。五个分区：**知识统计**（9 项指标：文档数、双索引 / 仅向量 / 仅图谱、分块、实体、关系等，纯统计不再管文档）、**知识空间**（空间树 + 空间内文档）、**检索问答**（向量检索 / 图谱检索 / 双路对比）、**向量召回历史**、**图谱召回历史** |
| | 实时库 · 知识空间 | 空间树按继承三态（inherit/restricted/isolated）展示，支持拖拽排序（同父兄弟，`PATCH /spaces/reorder`）与 👥 成员权限弹层；节点下文档 50 条/页分页展开；空间内文档行操作：**⇄ 移动**、**🗑 删除**、**⚡ 补图谱 / ⧗ 补向量**（可并行、可多篇同时补）；点行打开**文档详情**，原文分块与图谱实体/关系双 Tag 切换，缺哪侧给空态与补建引导；入库过程有真实步骤条（抓取→解析→清洗→分块→向量化→写 Milvus→图谱→完成，700ms 轮询） |
| 平台能力 | 提示词工程 | 模板版本列表、发布、激活 / 回滚、渲染预览 |
| | 记忆系统 | 短期会话、长期记忆、向量 / 图谱召回、记忆问答 |
| | 模型数据源 | 多数据源 CRUD、默认切换、连通性测试、调用历史 |
| | 媒体生成 | 文生图 / 图生图 / 视频生成，模型来自数据源 image_models / video_models，厂商产物转存本地 |
| | 技能管理 | **四个页签**：已安装（含「远程 / 异步」统计卡）/ 执行记录（远程、异步技能的账本：状态筛选、执行 ID、落点 Worker、尝试次数、耗时，点行开单条执行详情抽屉，排队 / 执行中每 2s 自刷新；失败可带着原输入重跑）/ 技能市场 / 市场配置。安装 / 启停 / 卸载 / 升级、从 URL 安装技能包（zip / SKILL.md / JSON）、手动粘贴 SKILL.md；行操作含**试跑**（`SkillRunDrawer`，三种模式共用，展示输出与耗时 / 异步轮询）与**共享 / 可使用人员**抽屉（同租户用户可看到并使用，但不能启停 / 卸载 / 再共享）；点行开**技能详情抽屉**（`SkillDetailDrawer`）：运行配置（执行模式 local / remote / async、直连 endpoint 或集群自注册、Worker 实例表与手工登记 / 摘除、超时重试并发等）、文件浏览、该技能的执行记录 |
| | MCP 工具 | 服务配置、探活、工具同步、语义召回、工具调用；平台内置 `platform` 服务（`mcpIsInternal` 判定，不参与共享）与 7 个只读工具在此可见；每个服务支持**共享 / 可使用人员**抽屉（同租户用户可使用，不可改 / 删 / 再共享） |
| | AI 平台 | 千问 / 百炼 MCP 广场：平台 CRUD（千问预设填好官方路径模板）、连通性测试、目录搜索 → 一键接入成本地 MCP 服务、按 mcpCode 直接接入 |
| | 评测中心 | 评测 Harness：用例集管理（含七类断言编辑）、启动 / 停止异步运行（进行中 3s 自动轮询）、报告抽屉（逐例得分 + 断言明细 + 原始输出 + **本次运行成本**，按 `ref_kind=harness_run` 归集） |
| | Agent 工厂 | Agent 定义（能力白名单、执行图、DAG 编排）、LLM 造 Agent、能力目录；每个 Agent 有**共享 / 可使用人员**抽屉（默认仅创建人可用，共享后同租户用户可查看并运行，不能修改 / 删除 / 再共享） |
| | 任务中心 | 任务列表 / 详情抽屉 / 事件链路 / 子任务树 / 取消重试 / 审批（批准、驳回）；详情里带 **Trace span 树**（task/llm/mcp/skill/rag/graphrag 分层与耗时）与单任务成本 |
| | 成本看板 | 对接 `GET /api/v2/usage/summary`：总成本 / 总 Tokens / 调用次数 / 分组数四张统计卡；时间窗（今天 / 近 7 天 / 近 30 天 / 本月）、来源筛选（LLM / Embedding / Rerank / MCP / Skill / Worker）、分组维度（按天 / Agent / 模型 / 来源 / 任务 / 归属 `harness_run:<id>`）；成本分布表按分组降序列出调用数、Tokens、成本（微元换算，展示层保留 4 位小数）；页尾说明口径与已知边界（只统计已上报成本，LLM 自动记账，其余需手动上报，租户由服务端按身份隔离） |
| 会话 | 会话 | 会话目录 + 多轮对话 + 消息链路弹层（召回明细、工具调用）+ 多角色辩论（暂停 / 恢复 / 叫停、增删角色） |
| 系统管理 | 租户管理 | 多租户隔离域：新建 / 改名 / 启停 / 删除；列表带成员数、任务数与内置标记（`public` 不可删，租户键创建后不可改） |
| | 用户管理 | 成员名册：按租户 / 角色 / 状态筛选，登记与编辑成员、改角色、停用、移除；名册只做管理，不参与登录认证 |

## 启动

```bash
# 1. 后端（新终端）
cd ../go_agent
go run ./cmd/go_agent -conf ./configs       # HTTP :8000（-conf 传目录）

# 2. 前端
cd ../frontend
npm install
npm run dev                                  # http://localhost:5173
```

开发服务器代理：`/api` → `http://localhost:8000`，无需处理 CORS。
如需指向其它后端，复制 `.env.example` 为 `.env` 并改 `VITE_PROXY_TARGET` / `VITE_API_BASE`。

## 构建与部署

```bash
npm run build      # 产物 dist/（base 为相对路径）
npm run preview    # 本地预览产物
```

生产把 `dist/` 交给 Nginx 等静态服务器，并把 `/api` 反代到 Go 后端；
`/mcp/platform` **不要**反代到公网（后端只允许回环访问，且平台数据敏感）。

## 脚本

| 命令 | 作用 |
| --- | --- |
| `npm run gen:sdk` | 由 `../go_agent/api/openapi.yaml` 生成 `src/api/generated/`（`make sdk` 同一入口） |
| `npm run test:sdk` | SDK 生成结果自检（操作数 / 命名空间） |
| `npm run smoke:pages` | 用 puppeteer-core 逐页冒烟（需先起后端与 dev server） |

## 代码结构

```text
src/
├── pages/            16 个页面（Dashboard / Knowledge（实时库） / MediaGen（媒体生成：
│                     文生图 / 图生图 / 视频生成，模型来自数据源 image_models / video_models）/
│                     Prompts / Memory / LLM / Skills / Mcp / AIPlatforms / Eval / Agents /
│                     Tasks / Cost（成本看板）/ Chats（含辩论视图）/ Tenants / Users）+ Login 登录页
├── components/       Sidebar、UI、Markdown、MermaidBlock、Subgraph、AgentFlow、
│                     knowledge/（Spaces 知识空间树 + 空间内文档 + 文档详情双 Tag、
│                     RagAnswer / GraphAnswer 检索结果）、IngestForm（三模式入库）、
│                     IngestSteps（入库步骤条）、Scope（知识作用域文案 / ScopeBadge 唯一来源）、
│                     TaskDetailDrawer（含 Trace span 树与成本）、ConvTraceDrawer、HistoryPanel、LLMCalls、DebateSetup、
│                     SkillDetailDrawer（技能详情：运行配置 / 文件 / 执行记录）、
│                     SkillRunDrawer（手动试跑）、SkillExecutionDrawer（单条执行详情，2s 轮询）、
│                     SkillExecutionForm（执行配置编辑）、SkillInstanceTable（Worker 实例表与手工登记）、
│                     skillRuntime.js（技能运行时纯函数：模式 / 状态文案与色调、时间与耗时格式化、注册示例）
├── api/generated/    proto → SDK（不要手改）
├── api/http.js       统一 fetch、错误处理、OPERATIONS 清单
├── api.js            旧签名兼容层（api.*）+ v2 兼容层（v2.*，内部全部转调生成 SDK，不再手写 URL）
└── styles.css        设计令牌 + 全局样式
```

## 约定

- **接口只走 SDK**：页面 import `{ rag, prompt, memory, llm, skill, mcp, agentfactory, conversation, history, aiplatform, harness, admin, auth, space, resource, usage, ops, trace, audit }`
  十九个命名空间（全部由 `../go_agent/api/openapi.yaml` 生成）。`/api/v2`（身份 / 空间 / 资源共享 / 成本 / 任务运维 / 链路 / 审计）已全部进契约，页面直接调对应命名空间即可。
- `src/api.js` 底部的 `v2.*` 与 `api.*` 只是**兼容旧页面的旧签名适配层**：内部仍转调生成 SDK（如 `v2.ingestUrl()` 把 camelCase 转成 `rag.ingestUrlWithProgress` 的 snake_case 入参），新页面不要再加进去。
- 改了 `api/*.proto` 后先 `make api && make sdk`，再改页面；不要在前端手写 URL。
- 用户列表（`admin.listUsers`）响应字段是 `items`（不是 `users`）；写共享 / 授权弹层时注意。
- 后端错误已统一映射（`ApiError`），页面只处理提示文案，不做状态码分支。
- 图表为纯 SVG / 手写 Canvas 实现（子图、趋势图），不引图表库。
- 深色 / 浅色跟随主题令牌（`:root` 里的 CSS 变量），新增组件不要硬编码颜色。
