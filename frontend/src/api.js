// 统一 API 入口。
//
// 所有接口都由 api/generated/ 下的 SDK 提供（该目录由 proto 契约生成，
// 见 frontend/scripts/gen-sdk.mjs）。页面直接使用 rag / prompt / memory / llm / skill / mcp /
// space / resource / usage / ops / trace 等命名空间；文件底部保留 api.* 旧签名与 v2.* 兼容层，
// 兼容早期页面，避免一次性大改。
import {
  rag,
  prompt,
  memory,
  llm,
  skill,
  mcp,
  agentfactory,
  history,
  conversation,
  aiplatform,
  harness,
  admin,
  auth,
  space,
  resource,
  usage,
  ops,
  trace,
  audit,
} from './api/generated/index.js';
import { ApiError, OPERATIONS, setAuthToken, authToken, clearAuthToken } from './api/http.js';

export {
  rag,
  prompt,
  memory,
  llm,
  skill,
  mcp,
  agentfactory,
  history,
  conversation,
  aiplatform,
  harness,
  admin,
  auth,
  space,
  resource,
  usage,
  ops,
  trace,
  audit,
  ApiError,
  OPERATIONS,
  // 登录态工具：Login 页与顶栏登出按钮用
  setAuthToken,
  authToken,
  clearAuthToken,
};

/**
 * V2 接口（/api/v2）兼容层。
 *
 * 空间、资源授权与共享、成本、任务运维、链路追踪、入库进度都已进入 proto 契约，
 * 由 api/generated 下的 SDK 按 openapi 元数据拼装请求（路径 / query / body 不再手写）。
 * 这里只保留页面既有的 `v2.xxx()` 调用签名做参数适配，新页面可直接用 `space` /
 * `resource` / `usage` / `ops` / `trace` 命名空间。
 *
 * 调用方要容忍「追踪未启用」：/traces 会返回 { enabled: false }（traces 可能被省略）。
 */
export const v2 = {
  /** 任务执行快照（snapshot_id / delegated_caps / trace_id 等 v1 未覆盖的字段） */
  taskDetail: (id) => ops.getTaskDetail({ id }),
  /** 链路：按 task_id 查（服务端校验任务归属），不传则浏览全局（需运维权限） */
  traces: (params = {}) => trace.listTraces(params),
  traceDetail: (traceId) => trace.getTrace({ trace_id: traceId }),
  /** 成本：单任务成本传 task_id；group_by 支持 agent/task/model/kind/day */
  usageSummary: (params = {}) => usage.summaryUsage(params),
  workers: () => ops.listWorkers(),
  leases: () => ops.listLeases(),
  deadLetters: () => ops.listDeadLetters(),

  // —— 知识空间（Confluence 式：工作空间 + 无限层级子目录 + 成员授权） ——
  /** 全部可见空间（含平台/租户/部门/个人/自定义；前端据此组树） */
  spaces: () => space.listSpaces(),
  spaceChildren: (id) => space.listSpaceChildren({ space_id: id }),
  spaceDetail: (id) => space.getSpace({ space_id: id }),
  /** 创建空间：{ name, parent_space_id, space_type, inheritance_mode, description } */
  createSpace: (payload) => space.createSpace(payload),
  /** 更新/移动：{ name?, description?, inheritance_mode?, parent_space_id? }（parent_space_id 出现即移动） */
  updateSpace: (id, payload) => space.updateSpace({ space_id: id, ...payload }),
  deleteSpace: (id) => space.deleteSpace({ space_id: id }),
  /** 空间显式授权清单 */
  spaceShares: (id) => space.listSpaceShares({ space_id: id }),
  /** 授权：{ principal_type: user|department|tenant, principal_id, actions: [read, write, manage_permission] } */
  grantSpace: (id, payload) => space.grantSpaceShare({ space_id: id, ...payload }),
  revokeSpace: (shareId) => space.revokeSpaceShare({ share_id: shareId }),
  /** 把文档移动到目标空间（权限双闸：文档可写 + 空间可管理） */
  moveDoc: (docId, spaceId) => space.moveDoc({ doc_id: docId, space_id: spaceId }),
  /** 同步索引：仅向量 → 补建图谱；仅图谱 → 补建向量；补齐后升级双索引 */
  syncDocIndex: (docId) => space.syncDocIndex({ doc_id: docId }),
  /** 兄弟空间排序：orderedIds 顺序即展示顺序（同一父节点下的兄弟整体重排） */
  reorderSpaces: (orderedIds) => space.reorderSpaces({ ordered_ids: orderedIds }),

  // —— Agent 可使用人员（共享：仅当前租户内用户） ——
  /** 列出 Agent 的共享用户（归属人/管理员可用） */
  agentShares: (agentKey) => resource.listAgentShares({ agent_key: agentKey }),
  /** 共享给同租户用户：{ agent_key, username }（授予 read + execute） */
  grantAgent: (payload) => resource.grantAgentShare(payload),
  /** 撤销共享：从 Agent 移除该用户 */
  revokeAgent: (agentKey, username) =>
    resource.revokeAgentShare({ agent_key: agentKey, username }),

  // —— MCP 服务可使用人员（共享：仅当前租户内用户） ——
  /** 列出 MCP 服务的共享用户（归属人/管理员可用） */
  mcpShares: (serverName) => resource.listMCPShares({ server_name: serverName }),
  /** 共享给同租户用户：{ server_name, username }（授予 read + execute，服务下所有工具可用） */
  grantMCP: (payload) => resource.grantMCPShare(payload),
  /** 撤销共享：从 MCP 服务移除该用户 */
  revokeMCP: (serverName, username) =>
    resource.revokeMCPShare({ server_name: serverName, username }),

  // —— 技能可使用人员（共享：仅当前租户内用户） ——
  /** 列出技能的共享用户（归属人/管理员可用） */
  skillShares: (skillName) => resource.listSkillShares({ skill_name: skillName }),
  /** 共享给同租户用户：{ skill_name, username }（授予 read + execute） */
  grantSkill: (payload) => resource.grantSkillShare(payload),
  /** 撤销共享：从技能移除该用户 */
  revokeSkill: (skillName, username) =>
    resource.revokeSkillShare({ skill_name: skillName, username }),

  // —— 入库执行进度（前端步骤条：抓取→解析→清洗→分块→向量化→写 Milvus→图谱→完成） ——
  /** 在线 URL 导入（progressId 自生成，入库期间用 ingestProgress 轮询） */
  ingestUrl: ({ url, docId = '', source = '', mode = 'both', spaceId = '', progressId = '' } = {}) =>
    rag.ingestUrlWithProgress({
      url,
      doc_id: docId,
      source,
      mode,
      space_id: spaceId,
      progress_id: progressId,
    }),
  /** 文本入库（progressId 自生成，入库期间用 ingestProgress 轮询） */
  ingest: ({ text, docId = '', source = '', mode = 'both', scope = '', spaceId = '', progressId = '' } = {}) =>
    rag.ingestWithProgress({
      text,
      doc_id: docId,
      source,
      mode,
      scope,
      space_id: spaceId,
      progress_id: progressId,
    }),
  /** 轮询入库进度：{ found, progress: { step, detail, done, error } } */
  ingestProgress: (id) => rag.getIngestProgress({ id }),
};

/** 旧版调用方式（Dashboard / Admin / 问答页仍在使用） */
export const api = {  health: () => rag.health(),

  // 业务线 1：混合检索 RAG
  ragIngest: (payload) => rag.ingest(payload),
  ragQuery: (payload) => rag.query(payload),

  // 业务线 2：GraphRAG
  graphIngest: (payload) => rag.graphIngest(payload),
  graphQuery: (payload) => rag.graphQuery(payload),

  // 文件解析与上传（multipart，file 字段）
  formats: () => rag.listFormats(),
  extract: (file) => rag.extractText({ file }),
  upload: (file, { mode = 'rag', docId = '', source = '', scope = '', spaceId = '' } = {}) =>
    rag.uploadAndIngest({ file, mode, doc_id: docId, source, scope, space_id: spaceId }),

  // 管理
  // stats 把 rag.Info() 的子字段摊平，兼容旧页面对 stats.embed_model 的直接取值
  stats: async () => {
    const data = await rag.getStats();
    return { ...(data.rag || {}), ...data };
  },
  docs: (params) => rag.listDocs(params),
  deleteDoc: (docId) => rag.deleteDoc({ doc_id: docId }),
  /** 文档原文分块（知识空间文档详情弹层） */
  docContent: (docId, limit = 100, options) => rag.docContent({ doc_id: docId, limit }, options),
  /** 在线 URL 导入：服务端拉取网页正文并入库（{ url, docId?, source?, mode?, spaceId? }） */
  ingestUrl: ({ url, docId = '', source = '', mode = 'rag', spaceId = '' } = {}) =>
    rag.ingestUrl({ url, doc_id: docId, source, mode, space_id: spaceId }),

  // 登录与身份（后端未开启 login 时 me 返回 404，App 据此跳过登录门）
  login: (payload) => auth.login(payload),
  authMe: () => auth.me({}),
};
