import { useCallback, useEffect, useState } from 'react';
import { admin, mcp, v2 } from '../api.js';
import { Alert, Badge, EmptyState, FormDrawer, Pagination, Panel, Spinner, StatCard, usePagedList } from '../components/UI.jsx';
import HistoryPanel from '../components/HistoryPanel.jsx';
import { IconLink, IconRefresh, IconSearch, IconTrash, IconUser } from '../components/Icons.jsx';

// MCP 管理面：
//   服务配置（MySQL）→ 连接（进程内实例，http.Client 运行时绑定）→ 工具同步
//   （MySQL → Embedding → Milvus 向量 + Redis 缓存）→ 语义召回 → 调用。
// mcpIsInternal 平台内置服务（platform）是公共能力，不参与共享。
const mcpIsInternal = (s) => (s?.name || '').trim().toLowerCase() === 'platform';

const TABS = [
  { key: 'servers', label: '服务' },
  { key: 'tools', label: '工具' },
  { key: 'recall', label: '语义召回' },
];

const TRANSPORTS = [
  { value: 'http', label: 'http · Streamable HTTP' },
  { value: 'stdio', label: 'stdio · 本地子进程' },
  { value: 'proxy', label: 'proxy · Swagger/OpenAPI 代理' },
];

// 代理鉴权方案：不同系统的 Token 获取差异都在这里统一
const AUTH_TYPES = [
  { value: 'none', label: 'none · 不鉴权' },
  { value: 'static', label: 'static · 固定 Token / 密钥' },
  { value: 'basic', label: 'basic · HTTP Basic' },
  { value: 'api_key', label: 'api_key · Header / Query 固定 key' },
  { value: 'login', label: 'login · 调登录接口换 Token' },
  { value: 'oauth2', label: 'oauth2 · client_credentials' },
];

// 服务上的连接类动作：同一个发请求、同一套刷新逻辑
const SERVER_ACTIONS = {
  connect: { label: '连接成功', call: (id) => mcp.connectMCPServer({ id }) },
  disconnect: { label: '已断开', call: (id) => mcp.disconnectMCPServer({ id }) },
  ping: { label: '探活成功', call: (id) => mcp.pingMCPServer({ id }) },
  sync: { label: '同步完成', call: (id) => mcp.syncMCPServer({ id }) },
};

function emptyForm() {
  return {
    id: '',
    name: '',
    namespace: '',
    transport: 'http',
    description: '',
    endpoint: '',
    command: '',
    args: '',
    headers: '',
    env: '',
    health_check_interval: '30',
    enabled: true,
    // —— proxy（Swagger/OpenAPI 导入） ——
    proxy_spec_url: '',
    proxy_spec_text: '',
    proxy_base_url: '',
    auth_type: 'none',
    auth_header: '',
    auth_prefix: '',
    auth_token: '',
    auth_in: 'header',
    auth_query_name: '',
    auth_username: '',
    auth_password: '',
    auth_login_url: '',
    auth_login_method: 'POST',
    auth_login_body: '',
    auth_login_headers: '',
    auth_token_path: '',
    auth_expire_path: '',
    auth_token_url: '',
    auth_client_id: '',
    auth_client_secret: '',
    auth_scope: '',
    req_timeout_ms: '30000',
    req_body_type: 'json',
    req_headers: '',
    req_query: '',
    proxy_snapshot: null, // 解析快照（编辑时原样带回，避免丢掉 ops/title）
  };
}

function formFrom(server) {
  const cfg = safeParse(server.proxy_config) || {};
  const auth = cfg.auth || {};
  const req = cfg.request || {};
  const snapshot = {};
  for (const k of ['ops', 'spec_title', 'spec_version', 'fetched_at']) {
    if (cfg[k] !== undefined) snapshot[k] = cfg[k];
  }
  return {
    id: server.id,
    name: server.name || '',
    namespace: server.namespace || '',
    transport: server.transport || 'http',
    description: server.description || '',
    endpoint: server.endpoint || '',
    command: server.command || '',
    args: (server.args || []).join('\n'),
    headers: server.headers && Object.keys(server.headers).length ? JSON.stringify(server.headers, null, 2) : '',
    env: server.env && Object.keys(server.env).length ? JSON.stringify(server.env, null, 2) : '',
    health_check_interval: server.health_check_interval ? String(server.health_check_interval) : '30',
    enabled: !!server.enabled,
    proxy_spec_url: cfg.spec_url || '',
    proxy_spec_text: cfg.spec_text || '',
    proxy_base_url: cfg.base_url || '',
    auth_type: auth.type || 'none',
    auth_header: auth.header || '',
    auth_prefix: auth.prefix || '',
    auth_token: auth.token || '',
    auth_in: auth.in || 'header',
    auth_query_name: auth.query_name || '',
    auth_username: auth.username || '',
    auth_password: auth.password || '',
    auth_login_url: auth.login_url || '',
    auth_login_method: auth.login_method || 'POST',
    auth_login_body: auth.login_body || '',
    auth_login_headers: auth.login_headers && Object.keys(auth.login_headers).length ? JSON.stringify(auth.login_headers, null, 2) : '',
    auth_token_path: auth.token_path || '',
    auth_expire_path: auth.expire_path || '',
    auth_token_url: auth.token_url || '',
    auth_client_id: auth.client_id || '',
    auth_client_secret: auth.client_secret || '',
    auth_scope: auth.scope || '',
    req_timeout_ms: req.timeout_ms ? String(req.timeout_ms) : '30000',
    req_body_type: req.body_type || 'json',
    req_headers: req.headers && Object.keys(req.headers).length ? JSON.stringify(req.headers, null, 2) : '',
    req_query: req.query && Object.keys(req.query).length ? JSON.stringify(req.query, null, 2) : '',
    proxy_snapshot: Object.keys(snapshot).length ? snapshot : null,
  };
}

// buildProxyConfig 把表单字段收敛成后端 ProxySpec（proxy_config JSON）
function buildProxyConfig(form, { withSnapshot = true } = {}) {
  const auth = { type: form.auth_type || 'none' };
  if (form.auth_header.trim()) auth.header = form.auth_header.trim();
  if (form.auth_prefix.trim()) auth.prefix = form.auth_prefix;
  switch (auth.type) {
    case 'static':
      auth.token = form.auth_token;
      break;
    case 'basic':
      auth.username = form.auth_username;
      auth.password = form.auth_password;
      break;
    case 'api_key':
      auth.token = form.auth_token;
      auth.in = form.auth_in || 'header';
      if (auth.in === 'query') auth.query_name = form.auth_query_name.trim();
      break;
    case 'login': {
      auth.login_url = form.auth_login_url.trim();
      auth.login_method = form.auth_login_method || 'POST';
      auth.username = form.auth_username;
      auth.password = form.auth_password;
      if (form.auth_login_body.trim()) auth.login_body = form.auth_login_body;
      const lh = parseMap(form.auth_login_headers, '登录接口请求头');
      if (Object.keys(lh).length) auth.login_headers = lh;
      auth.token_path = form.auth_token_path.trim();
      if (form.auth_expire_path.trim()) auth.expire_path = form.auth_expire_path.trim();
      break;
    }
    case 'oauth2':
      auth.token_url = form.auth_token_url.trim();
      auth.client_id = form.auth_client_id.trim();
      auth.client_secret = form.auth_client_secret;
      if (form.auth_scope.trim()) auth.scope = form.auth_scope.trim();
      break;
    default:
      break;
  }
  const request = {
    timeout_ms: Number(form.req_timeout_ms) || 30000,
    body_type: form.req_body_type || 'json',
  };
  const reqHeaders = parseMap(form.req_headers, '默认请求头');
  if (Object.keys(reqHeaders).length) request.headers = reqHeaders;
  const reqQuery = parseMap(form.req_query, '固定 query 参数');
  if (Object.keys(reqQuery).length) request.query = reqQuery;

  const cfg = { auth, request };
  if (form.proxy_spec_url.trim()) cfg.spec_url = form.proxy_spec_url.trim();
  if (form.proxy_spec_text.trim()) cfg.spec_text = form.proxy_spec_text;
  if (form.proxy_base_url.trim()) cfg.base_url = form.proxy_base_url.trim();
  if (withSnapshot && form.proxy_snapshot) Object.assign(cfg, form.proxy_snapshot);
  return cfg;
}

// proxyDisplay 服务行的地址展示：代理用解析出的 base_url，其余沿用原逻辑
function proxyDisplay(s) {
  if (s.transport !== 'proxy') {
    return s.transport === 'http' ? s.endpoint : [s.command, ...(s.args || [])].join(' ');
  }
  const cfg = safeParse(s.proxy_config) || {};
  return cfg.base_url || s.endpoint || cfg.spec_url || '（待解析文档）';
}

// routeDisplay 工具行的 METHOD + 路径
function routeDisplay(t) {
  const r = safeParse(t.route);
  if (!r || !r.method) return null;
  return { method: r.method, path: r.path };
}

function transportTone(transport) {
  if (transport === 'proxy') return 'violet';
  return transport === 'http' ? 'indigo' : 'teal';
}

function formatTime(v) {
  if (!v) return '—';
  const d = new Date(v);
  if (Number.isNaN(d.getTime())) return v;
  return d.toLocaleString('zh-CN', { hour12: false });
}

// 表单里的 JSON 对象字段：空串视为 {}，非法 JSON 直接抛错由页面展示
function parseMap(text, label) {
  const raw = text.trim();
  if (!raw) return {};
  let data;
  try {
    data = JSON.parse(raw);
  } catch {
    throw new Error(`${label} 需为 JSON 对象，例如 {"Authorization":"Bearer xxx"}`);
  }
  if (data === null || typeof data !== 'object' || Array.isArray(data)) {
    throw new Error(`${label} 需为 JSON 对象（键值对），不能是数组或字面量`);
  }
  for (const [k, v] of Object.entries(data)) {
    if (typeof v !== 'string') throw new Error(`${label}.${k} 的值必须是字符串`);
  }
  return data;
}

function safeParse(text) {
  if (!text) return null;
  try {
    return JSON.parse(text);
  } catch {
    return null;
  }
}

// 按 input_schema 生成参数骨架：有 required 就只列必填，否则列出全部属性
function argsSkeleton(tool) {
  const schema = safeParse(tool?.input_schema);
  const props = schema?.properties;
  if (!props || typeof props !== 'object') return '{}';
  const required = new Set(Array.isArray(schema.required) ? schema.required : []);
  const out = {};
  for (const [key, def] of Object.entries(props)) {
    if (required.size > 0 && !required.has(key)) continue;
    out[key] = sampleValue(def);
  }
  return JSON.stringify(out, null, 2);
}

function sampleValue(def) {
  if (def?.default !== undefined) return def.default;
  if (Array.isArray(def?.enum) && def.enum.length) return def.enum[0];
  switch (def?.type) {
    case 'integer':
    case 'number':
      return 0;
    case 'boolean':
      return false;
    case 'array':
      return [];
    case 'object':
      return {};
    default:
      return '';
  }
}

function syncLine(r) {
  if (!r) return '';
  return `拉取 ${r.fetched ?? 0} · 新增 ${r.added ?? 0} · 更新 ${r.updated ?? 0} · 移除 ${r.removed ?? 0} · 向量化 ${r.vectorized ?? 0}`;
}

export default function Mcp() {
  const [tab, setTab] = useState('servers');
  const [stats, setStats] = useState(null);
  const [servers, setServers] = useState([]);
  const [namespaces, setNamespaces] = useState([]);
  const [detail, setDetail] = useState(null);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [busy, setBusy] = useState('');

  // 新建 / 编辑表单
  const [showForm, setShowForm] = useState(false);
  const [form, setForm] = useState(emptyForm());
  // 代理文档解析预览（保存前确认接口清单）
  const [proxyPreview, setProxyPreview] = useState(null);

  // 运行时 http.Client（不落库，只影响当前进程）
  const [client, setClient] = useState({ timeout_seconds: '', proxy_url: '', insecure_tls: false });

  // 工具页
  const [tools, setTools] = useState([]);
  const [filter, setFilter] = useState({ mcp_server_id: '', namespace: '', q: '', vectorized: '' });

  // 工具调用
  const [callTarget, setCallTarget] = useState(null);
  const [callArgs, setCallArgs] = useState('{}');
  const [callOut, setCallOut] = useState(null);

  // 工具策略（幂等设置 / 审核设置）
  const [policyTarget, setPolicyTarget] = useState(null);
  const [policyForm, setPolicyForm] = useState({ idempotent: true, require_approval: false, approvers: [] });
  const [policyUsers, setPolicyUsers] = useState([]);

  // 语义召回
  const [recallQuery, setRecallQuery] = useState('');
  const [recallNs, setRecallNs] = useState('');
  const [hits, setHits] = useState([]);

  // 可使用人员（共享：默认当前用户，可加同租户用户）
  const [shareTarget, setShareTarget] = useState(null);
  const [shareUsers, setShareUsers] = useState([]);
  const [shares, setShares] = useState([]);
  const [sharePick, setSharePick] = useState('');
  const [shareError, setShareError] = useState('');

  // 列表分页：服务 / 工具（筛选变化时回到第 1 页）
  const serverPg = usePagedList(servers, { size: 10, resetKey: '' });
  const toolPg = usePagedList(tools, { size: 10, resetKey: `${filter.mcp_server_id}|${filter.namespace}|${filter.vectorized}|${filter.q}` });

  const loadServers = useCallback(async () => {
    setError('');
    try {
      const [st, list, ns] = await Promise.all([
        mcp.getMCPStats(),
        mcp.listMCPServers({ limit: 200 }),
        mcp.listMCPNamespaces(),
      ]);
      setStats(st);
      setServers(list.servers || []);
      setNamespaces(ns.namespaces || []);
    } catch (err) {
      setError(err.message);
    }
  }, []);

  useEffect(() => {
    loadServers();
  }, [loadServers]);

  const loadTools = useCallback(async () => {
    try {
      const res = await mcp.listMCPTools({ ...filter, limit: 200 });
      setTools(res.tools || []);
    } catch (err) {
      setError(err.message);
    }
  }, [filter]);

  useEffect(() => {
    if (tab === 'tools') loadTools();
  }, [tab, loadTools]);

  // act：统一 loading / 错误 / 提示，返回结果便于调用方决定是否刷新
  const act = async (tag, fn) => {
    setBusy(tag);
    setError('');
    setNotice('');
    try {
      return await fn();
    } catch (err) {
      setError(err.message);
      return null;
    } finally {
      setBusy('');
    }
  };

  const refreshDetail = async (id) => {
    const sv = await act(`detail-${id}`, () => mcp.getMCPServer({ id }));
    if (sv) setDetail(sv);
  };

  const runServerAction = async (s, kind) => {
    const def = SERVER_ACTIONS[kind];
    const res = await act(`${kind}-${s.id}`, () => def.call(s.id));
    if (!res) return;
    let msg = `${s.name} ${def.label}`;
    if (kind === 'sync') {
      msg += `：${syncLine(res.result)}`;
      if (res.result?.warning) msg += `（${res.result.warning}）`;
    }
    setNotice(msg);
    await loadServers();
    if (detail?.id === s.id) await refreshDetail(s.id);
    if (tab === 'tools') await loadTools();
  };

  const syncAll = async () => {
    const res = await act('sync-all', () => mcp.syncAllMCPServers());
    if (!res) return;
    const results = res.results || [];
    const total = results.reduce(
      (acc, r) => ({
        added: acc.added + (r.added || 0),
        updated: acc.updated + (r.updated || 0),
        removed: acc.removed + (r.removed || 0),
        vectorized: acc.vectorized + (r.vectorized || 0),
        warn: acc.warn + (r.warning ? 1 : 0),
      }),
      { added: 0, updated: 0, removed: 0, vectorized: 0, warn: 0 },
    );
    setNotice(
      `已同步 ${results.length} 个服务：新增 ${total.added} · 更新 ${total.updated} · 移除 ${total.removed} · 向量化 ${total.vectorized}` +
        (total.warn ? `（${total.warn} 个服务有告警）` : ''),
    );
    await loadServers();
    if (tab === 'tools') await loadTools();
  };

  const submitServer = async () => {
    let headers;
    let env;
    try {
      headers = parseMap(form.headers, 'headers');
      env = parseMap(form.env, 'env');
    } catch (err) {
      setError(err.message);
      return;
    }
    const isHTTP = form.transport === 'http';
    const isProxy = form.transport === 'proxy';
    let proxyConfig = '';
    if (isProxy) {
      try {
        proxyConfig = JSON.stringify(buildProxyConfig(form));
      } catch (err) {
        setError(err.message);
        return;
      }
      if (!form.proxy_spec_url.trim() && !form.proxy_spec_text.trim()) {
        setError('代理模式需要填「文档地址」或粘贴「文档内容」');
        return;
      }
    }
    const payload = {
      name: form.name.trim(),
      namespace: form.namespace.trim(),
      transport: form.transport,
      description: form.description.trim(),
      health_check_interval: Number(form.health_check_interval) || 30,
      enabled: form.enabled ? 'true' : 'false',
      endpoint: isHTTP ? form.endpoint.trim() : isProxy ? form.proxy_base_url.trim() : '',
      headers: isHTTP ? headers : {},
      command: isHTTP || isProxy ? '' : form.command.trim(),
      args:
        isHTTP || isProxy
          ? []
          : form.args
              .split('\n')
              .map((v) => v.trim())
              .filter(Boolean),
      env: isHTTP || isProxy ? {} : env,
      proxy_config: proxyConfig,
    };
    const editing = !!form.id;
    const res = await act('save', () =>
      editing ? mcp.updateMCPServer({ id: form.id, ...payload }) : mcp.createMCPServer(payload),
    );
    if (!res) return;
    setNotice(
      isProxy
        ? `${res.name} 已${editing ? '保存' : '创建'}，解析到 ${res.tool_count ?? 0} 个接口`
        : editing
          ? `${res.name} 已保存`
          : `${res.name} 已创建，可点击「连接」拉取工具`,
    );
    setShowForm(false);
    setForm(emptyForm());
    setProxyPreview(null);
    await loadServers();
    if (editing && detail?.id === res.id) setDetail(res);
  };

  // runPreview 解析文档预览接口清单（不落库）
  const runPreview = async () => {
    setError('');
    setProxyPreview(null);
    if (!form.proxy_spec_url.trim() && !form.proxy_spec_text.trim()) {
      setError('先填文档地址或粘贴文档内容');
      return;
    }
    let raw;
    try {
      raw = JSON.stringify(buildProxyConfig(form, { withSnapshot: false }));
    } catch (err) {
      setError(err.message);
      return;
    }
    const res = await act('preview', () => mcp.previewMCPProxySpec({ proxy_config: raw }));
    if (!res) return;
    setProxyPreview(res);
    if (res.base_url) setForm((f) => ({ ...f, proxy_base_url: res.base_url }));
  };

  const deleteServer = async (s) => {
    const res = await act(`del-${s.id}`, () => mcp.deleteMCPServer({ id: s.id }));
    if (!res) return;
    setNotice(`${s.name} 已删除（连带工具、向量与缓存）`);
    if (detail?.id === s.id) setDetail(null);
    await loadServers();
    if (tab === 'tools') await loadTools();
  };

  const toggleServer = async (s) => {
    const res = await act(`tg-${s.id}`, () => mcp.toggleMCPServer({ id: s.id, enabled: !s.enabled }));
    if (!res) return;
    // protojson 会省略 false 字段，所以按操作意图提示而不是读响应值
    setNotice(`${s.name} 已${!s.enabled ? '启用' : '停用'}`);
    await loadServers();
  };

  // —— 可使用人员（共享：默认当前用户，可加同租户用户） ——
  const openShares = async (s) => {
    setShareTarget(s); setSharePick(''); setShareError(''); setShares([]);
    try {
      const [us, ss] = await Promise.all([
        admin.listUsers({ limit: 200 }).catch(() => ({ users: [] })),
        v2.mcpShares(s.name),
      ]);
      setShareUsers(us.users || []);
      setShares(ss.shares || []);
    } catch (e) { setShareError(String(e?.message || e)); }
  };

  const reloadShares = async () => {
    if (!shareTarget) return;
    try {
      const ss = await v2.mcpShares(shareTarget.name);
      setShares(ss.shares || []);
    } catch (e) { setShareError(String(e?.message || e)); }
  };

  const grantShare = async () => {
    if (!shareTarget || !sharePick) return;
    setShareError('');
    try {
      await v2.grantMCP({ server_name: shareTarget.name, username: sharePick });
      setSharePick('');
      await reloadShares();
      setNotice(`已将「${shareTarget.name}」的工具共享给 ${sharePick}`);
    } catch (e) { setShareError(String(e?.message || e)); }
  };

  const revokeShare = async (username) => {
    if (!shareTarget || !window.confirm(`撤销 ${username} 对「${shareTarget.name}」工具的使用权限？`)) return;
    setShareError('');
    try {
      await v2.revokeMCP(shareTarget.name, username);
      await reloadShares();
      setNotice(`已撤销 ${username} 的使用权限`);
    } catch (e) { setShareError(String(e?.message || e)); }
  };

  const applyClient = async () => {
    if (!detail) return;
    const res = await act('client', () =>
      mcp.setMCPClient({
        id: detail.id,
        client: {
          timeout_seconds: Number(client.timeout_seconds) || 0,
          proxy_url: client.proxy_url.trim(),
          insecure_tls: !!client.insecure_tls,
        },
      }),
    );
    if (!res) return;
    setNotice(`${detail.name} 的 http.Client 已更新${res.running ? '，已重连' : ''}`);
    await refreshDetail(detail.id);
    await loadServers();
  };

  const toggleTool = async (t) => {
    const res = await act(`tt-${t.id}`, () => mcp.toggleMCPTool({ id: t.id, enabled: !t.enabled }));
    if (!res) return;
    setNotice(`${res.unique_name} 已${!t.enabled ? '启用' : '停用'}`);
    await loadTools();
    await loadServers();
  };

  const deleteTool = async (t) => {
    const res = await act(`dt-${t.id}`, () => mcp.deleteMCPTool({ id: t.id }));
    if (!res) return;
    setNotice(`${t.unique_name} 已删除`);
    if (callTarget?.id === t.id) setCallTarget(null);
    await loadTools();
    await loadServers();
  };

  const openCall = (tool) => {
    setCallTarget(tool);
    setCallArgs(argsSkeleton(tool));
    setCallOut(null);
    setError('');
  };

  // —— 工具策略：幂等设置 / 审核设置 ——
  const openPolicy = async (tool) => {
    setError('');
    setPolicyTarget(tool);
    setPolicyForm({
      idempotent: !!tool.idempotent,
      require_approval: !!tool.require_approval,
      approvers: Array.isArray(tool.approvers) ? [...tool.approvers] : [],
    });
    try {
      const us = await admin.listUsers({ limit: 200 });
      setPolicyUsers(us.users || []);
    } catch {
      setPolicyUsers([]);
    }
  };

  const toggleApprover = (username) => {
    setPolicyForm((f) => ({
      ...f,
      approvers: f.approvers.some((a) => a.toLowerCase() === username.toLowerCase())
        ? f.approvers.filter((a) => a.toLowerCase() !== username.toLowerCase())
        : [...f.approvers, username],
    }));
  };

  const savePolicy = async () => {
    if (!policyTarget) return;
    const payload = {
      id: policyTarget.id,
      idempotent: !!policyForm.idempotent,
      require_approval: !!policyForm.require_approval,
      approvers: policyForm.require_approval ? policyForm.approvers : [],
    };
    const res = await act('policy', () => mcp.updateMCPTool(payload));
    if (!res) return;
    // protojson 会省略 false / 空数组字段，这里按提交值落回本地状态而不是读响应
    const next = {
      ...policyTarget,
      ...res,
      idempotent: payload.idempotent,
      require_approval: payload.require_approval,
      approvers: payload.approvers,
    };
    setTools((prev) => prev.map((t) => (t.id === next.id ? next : t)));
    setNotice(
      `${next.unique_name} 策略已保存：${payload.idempotent ? '需要幂等' : '不需要幂等'} · ${
        payload.require_approval
          ? `需人工审核${payload.approvers.length ? `（${payload.approvers.join('、')}）` : '（未指定审核人，按默认规则）'}`
          : '免审核'
      }`,
    );
    setPolicyTarget(null);
  };

  const runCall = async () => {
    if (!callTarget) return;
    if (callArgs.trim()) {
      const parsed = safeParse(callArgs);
      if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
        setError('参数需为 JSON 对象，例如 {"owner":"octocat"}');
        return;
      }
    }
    const res = await act('call', () => mcp.callMCPTool({ id: callTarget.id, arguments: callArgs.trim() || '{}' }));
    if (res) setCallOut(res);
  };

  const runRecall = async () => {
    if (!recallQuery.trim()) return;
    const res = await act('recall', () =>
      mcp.searchMCPTools({ q: recallQuery.trim(), namespace: recallNs, limit: 10 }),
    );
    if (!res) return;
    setHits(res.hits || []);
    if (!res.hits?.length) setNotice('没有召回结果：确认工具已同步且 vectorized 为 true');
  };

  const openToolsOf = (server) => {
    setFilter({ ...filter, mcp_server_id: server.id });
    setTab('tools');
  };

  const runningCount = servers.filter((s) => s.status?.running).length;

  return (
    <div className="stack">
      <div className="stat-grid">
        <StatCard label="服务总数" value={stats?.servers ?? 0} hint={`启用 ${stats?.enabled_servers ?? 0} 个`} tone="blue" />
        <StatCard label="运行中" value={stats?.running ?? runningCount} hint="进程内持有实例数" tone="teal" />
        <StatCard label="工具总数" value={stats?.tools ?? 0} hint={`启用 ${stats?.enabled_tools ?? 0} 个`} tone="indigo" />
        <StatCard label="已向量化" value={stats?.vectorized ?? 0} hint={`${stats?.namespaces ?? 0} 个命名空间`} tone="violet" />
      </div>

      {error && <Alert type="error">{error}</Alert>}
      {notice && <Alert type="success">{notice}</Alert>}

      <div className="tabs">
        {TABS.map((t) => (
          <button
            key={t.key}
            type="button"
            className={`tab${tab === t.key ? ' active' : ''}`}
            onClick={() => setTab(t.key)}
          >
            {t.label}
          </button>
        ))}
        <div style={{ marginLeft: 'auto', display: 'flex', gap: 8 }}>
          <button className="btn ghost sm" type="button" onClick={syncAll} disabled={busy === 'sync-all'}>
            {busy === 'sync-all' ? <Spinner text="同步中" /> : '全部同步'}
          </button>
          <button className="btn ghost sm" type="button" onClick={loadServers}>
            <IconRefresh size={15} /> 刷新
          </button>
        </div>
      </div>

      {tab === 'servers' && (
        <>
          <Panel
            title="MCP 服务"
            desc="配置存 MySQL；连接由进程内 Manager 持有，http.Client 运行时绑定、不落库"
            actions={
              <button
                className="btn ghost sm"
                type="button"
                onClick={() => {
                  setForm(emptyForm());
                  setShowForm((v) => !(showForm && !form.id));
                }}
              >
                {showForm && !form.id ? '收起' : '新建服务'}
              </button>
            }
          >
            {servers.length === 0 ? (
              <EmptyState
                icon={IconLink}
                title="还没有 MCP 服务"
                desc="新建 http / stdio 服务，或用 proxy 导入 Swagger 文档把接口变成工具"
              />
            ) : (
              <div className="table-wrap">
                <table className="table">
                  <thead>
                    <tr>
                      <th>服务</th>
                      <th>传输</th>
                      <th>状态</th>
                      <th className="num">工具</th>
                      <th>最近同步</th>
                      <th className="num">操作</th>
                    </tr>
                  </thead>
                  <tbody>
                    {serverPg.paged.map((s) => {
                      const running = !!s.status?.running;
                      return (
                        <tr key={s.id} className={s.id === detail?.id ? 'row-active' : ''}>
                          <td>
                            <div className="cell-main">
                              {s.name}
                              {!s.enabled && <Badge tone="warn">停用</Badge>}
                            </div>
                            <div className="cell-sub mono ellipsis" style={{ maxWidth: 420 }} title={proxyDisplay(s)}>
                              {s.namespace} · {proxyDisplay(s)}
                            </div>
                          </td>
                          <td>
                            <Badge tone={transportTone(s.transport)}>{s.transport}</Badge>
                            {s.transport === 'proxy' && (
                              <div className="cell-sub">API 代理</div>
                            )}
                          </td>
                          <td>
                            {running ? <Badge tone="ok">运行中</Badge> : <Badge>未连接</Badge>}
                            {s.status?.error_msg && (
                              <span title={s.status.error_msg}>
                                <Badge tone="warn">有错误</Badge>
                              </span>
                            )}
                          </td>
                          <td className="num">{s.tool_count ?? 0}</td>
                          <td className="mono">{formatTime(s.status?.last_sync_at)}</td>
                          <td className="num">
                            {running ? (
                              <button
                                className="btn ghost sm"
                                type="button"
                                disabled={busy === `disconnect-${s.id}`}
                                onClick={() => runServerAction(s, 'disconnect')}
                              >
                                断开
                              </button>
                            ) : (
                              <button
                                className="btn ghost sm"
                                type="button"
                                disabled={busy === `connect-${s.id}`}
                                onClick={() => runServerAction(s, 'connect')}
                              >
                                {busy === `connect-${s.id}` ? <Spinner text="连接" /> : '连接'}
                              </button>
                            )}
                            <button
                              className="btn ghost sm"
                              type="button"
                              disabled={busy === `ping-${s.id}`}
                              onClick={() => runServerAction(s, 'ping')}
                            >
                              探活
                            </button>
                            <button
                              className="btn ghost sm"
                              type="button"
                              disabled={busy === `sync-${s.id}`}
                              onClick={() => runServerAction(s, 'sync')}
                            >
                              {busy === `sync-${s.id}` ? <Spinner text="同步" /> : '同步'}
                            </button>
                            <button className="btn ghost sm" type="button" onClick={() => refreshDetail(s.id)}>
                              详情
                            </button>
                            {!mcpIsInternal(s) && (
                              <button className="btn ghost sm" type="button" onClick={() => openShares(s)} title="指定可使用人员（共享给同租户用户）">
                                <IconUser size={14} /> 共享
                              </button>
                            )}
                            <button
                              className="btn ghost sm"
                              type="button"
                              onClick={() => {
                                setForm(formFrom(s));
                                setShowForm(true);
                              }}
                            >
                              编辑
                            </button>
                            <button
                              className="btn ghost sm"
                              type="button"
                              onClick={() => toggleServer(s)}
                              disabled={busy === `tg-${s.id}`}
                            >
                              {s.enabled ? '停用' : '启用'}
                            </button>
                            <button
                              className="btn danger sm"
                              type="button"
                              disabled={busy === `del-${s.id}`}
                              onClick={() => deleteServer(s)}
                            >
                              {busy === `del-${s.id}` ? <Spinner text="删除" /> : <IconTrash size={14} />}
                            </button>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}

            <Pagination page={serverPg.page} pages={serverPg.pages} total={serverPg.total} size={serverPg.size} onPage={serverPg.setPage} onSize={serverPg.setSize} />

            {showForm && (
              <FormDrawer
                title={form.id ? `编辑服务 · ${form.name}` : '新建服务'}
                desc={form.id ? '名称是主键不可改；修改配置后需重新连接生效' : '配置存 MySQL；连接由进程内 Manager 持有'}
                onClose={() => {
                  setForm(emptyForm());
                  setShowForm(false);
                }}
              >
              <div className="form">
                <div className="query-row">
                  <label className="field inline">
                    <span className="field-label">服务名称（全局唯一）</span>
                    <input
                      className="input mono"
                      placeholder="github-mcp"
                      value={form.name}
                      onChange={(e) => setForm({ ...form, name: e.target.value })}
                    />
                  </label>
                  <label className="field inline">
                    <span className="field-label">命名空间（工具唯一名前缀）</span>
                    <input
                      className="input mono"
                      placeholder="github"
                      value={form.namespace}
                      onChange={(e) => setForm({ ...form, namespace: e.target.value })}
                    />
                  </label>
                  <label className="field inline">
                    <span className="field-label">传输协议</span>
                    <select
                      className="input"
                      value={form.transport}
                      onChange={(e) => setForm({ ...form, transport: e.target.value })}
                    >
                      {TRANSPORTS.map((t) => (
                        <option key={t.value} value={t.value}>
                          {t.label}
                        </option>
                      ))}
                    </select>
                  </label>
                  <label className="field inline">
                    <span className="field-label">探活间隔（秒）</span>
                    <input
                      className="input mono"
                      value={form.health_check_interval}
                      onChange={(e) => setForm({ ...form, health_check_interval: e.target.value })}
                    />
                  </label>
                </div>

                {form.transport === 'proxy' ? (
                  <>
                    <div className="query-row">
                      <label className="field inline">
                        <span className="field-label">文档地址（Spec URL）</span>
                        <input
                          className="input mono"
                          placeholder="https://api.example.com/v3/api-docs"
                          value={form.proxy_spec_url}
                          onChange={(e) => setForm({ ...form, proxy_spec_url: e.target.value })}
                        />
                      </label>
                      <label className="field inline">
                        <span className="field-label">Base URL（覆盖文档声明，可留空）</span>
                        <input
                          className="input mono"
                          placeholder="https://api.example.com"
                          value={form.proxy_base_url}
                          onChange={(e) => setForm({ ...form, proxy_base_url: e.target.value })}
                        />
                      </label>
                    </div>
                    <label className="field">
                      <span className="field-label">或直接粘贴文档内容（JSON / YAML，优先于上面的地址）</span>
                      <textarea
                        className="textarea mono"
                        rows={5}
                        placeholder={'openapi: 3.0.1\npaths:\n  /users:\n    get:\n      operationId: listUsers ...'}
                        value={form.proxy_spec_text}
                        onChange={(e) => setForm({ ...form, proxy_spec_text: e.target.value })}
                      />
                    </label>

                    <div className="field-label" style={{ marginTop: 4 }}>Token 获取方案（不同系统的鉴权差异在这里统一）</div>
                    <div className="query-row">
                      <label className="field inline">
                        <span className="field-label">鉴权类型</span>
                        <select
                          className="input"
                          value={form.auth_type}
                          onChange={(e) => setForm({ ...form, auth_type: e.target.value })}
                        >
                          {AUTH_TYPES.map((a) => (
                            <option key={a.value} value={a.value}>{a.label}</option>
                          ))}
                        </select>
                      </label>
                      {form.auth_type !== 'none' && (
                        <>
                          <label className="field inline">
                            <span className="field-label">注入头名（默认 Authorization）</span>
                            <input
                              className="input mono"
                              placeholder="Authorization"
                              value={form.auth_header}
                              onChange={(e) => setForm({ ...form, auth_header: e.target.value })}
                            />
                          </label>
                          <label className="field inline">
                            <span className="field-label">值前缀（如 Bearer ）</span>
                            <input
                              className="input mono"
                              placeholder="Bearer "
                              value={form.auth_prefix}
                              onChange={(e) => setForm({ ...form, auth_prefix: e.target.value })}
                            />
                          </label>
                        </>
                      )}
                    </div>

                    {(form.auth_type === 'static' || form.auth_type === 'api_key') && (
                      <div className="query-row">
                        <label className="field inline">
                          <span className="field-label">Token / Key</span>
                          <input
                            className="input mono"
                            value={form.auth_token}
                            onChange={(e) => setForm({ ...form, auth_token: e.target.value })}
                          />
                        </label>
                        {form.auth_type === 'api_key' && (
                          <>
                            <label className="field inline">
                              <span className="field-label">注入位置</span>
                              <select
                                className="input"
                                value={form.auth_in}
                                onChange={(e) => setForm({ ...form, auth_in: e.target.value })}
                              >
                                <option value="header">header</option>
                                <option value="query">query</option>
                              </select>
                            </label>
                            {form.auth_in === 'query' && (
                              <label className="field inline">
                                <span className="field-label">Query 参数名</span>
                                <input
                                  className="input mono"
                                  placeholder="apikey"
                                  value={form.auth_query_name}
                                  onChange={(e) => setForm({ ...form, auth_query_name: e.target.value })}
                                />
                              </label>
                            )}
                          </>
                        )}
                      </div>
                    )}

                    {(form.auth_type === 'basic' || form.auth_type === 'login') && (
                      <div className="query-row">
                        <label className="field inline">
                          <span className="field-label">用户名 / 账号</span>
                          <input
                            className="input mono"
                            value={form.auth_username}
                            onChange={(e) => setForm({ ...form, auth_username: e.target.value })}
                          />
                        </label>
                        <label className="field inline">
                          <span className="field-label">密码</span>
                          <input
                            className="input mono"
                            type="password"
                            value={form.auth_password}
                            onChange={(e) => setForm({ ...form, auth_password: e.target.value })}
                          />
                        </label>
                      </div>
                    )}

                    {form.auth_type === 'login' && (
                      <>
                        <div className="query-row">
                          <label className="field inline">
                            <span className="field-label">登录接口地址</span>
                            <input
                              className="input mono"
                              placeholder="https://sso.example.com/api/login"
                              value={form.auth_login_url}
                              onChange={(e) => setForm({ ...form, auth_login_url: e.target.value })}
                            />
                          </label>
                          <label className="field inline">
                            <span className="field-label">方法</span>
                            <select
                              className="input"
                              value={form.auth_login_method}
                              onChange={(e) => setForm({ ...form, auth_login_method: e.target.value })}
                            >
                              <option value="POST">POST</option>
                              <option value="GET">GET</option>
                            </select>
                          </label>
                          <label className="field inline">
                            <span className="field-label">Token 路径</span>
                            <input
                              className="input mono"
                              placeholder="data.access_token"
                              value={form.auth_token_path}
                              onChange={(e) => setForm({ ...form, auth_token_path: e.target.value })}
                            />
                          </label>
                          <label className="field inline">
                            <span className="field-label">过期秒数路径（可选）</span>
                            <input
                              className="input mono"
                              placeholder="data.expires_in"
                              value={form.auth_expire_path}
                              onChange={(e) => setForm({ ...form, auth_expire_path: e.target.value })}
                            />
                          </label>
                        </div>
                        <label className="field">
                          <span className="field-label">登录请求体（JSON 模板，支持 {'${username}'} {'${password}'}；留空用默认）</span>
                          <textarea
                            className="textarea mono"
                            rows={2}
                            placeholder={'{"username":"${username}","password":"${password}"}'}
                            value={form.auth_login_body}
                            onChange={(e) => setForm({ ...form, auth_login_body: e.target.value })}
                          />
                        </label>
                        <label className="field">
                          <span className="field-label">登录接口额外请求头（JSON 对象，可选）</span>
                          <textarea
                            className="textarea mono"
                            rows={2}
                            placeholder={'{\n  "X-Tenant": "acme"\n}'}
                            value={form.auth_login_headers}
                            onChange={(e) => setForm({ ...form, auth_login_headers: e.target.value })}
                          />
                        </label>
                      </>
                    )}

                    {form.auth_type === 'oauth2' && (
                      <div className="query-row">
                        <label className="field inline">
                          <span className="field-label">Token 地址</span>
                          <input
                            className="input mono"
                            placeholder="https://auth.example.com/oauth/token"
                            value={form.auth_token_url}
                            onChange={(e) => setForm({ ...form, auth_token_url: e.target.value })}
                          />
                        </label>
                        <label className="field inline">
                          <span className="field-label">client_id</span>
                          <input
                            className="input mono"
                            value={form.auth_client_id}
                            onChange={(e) => setForm({ ...form, auth_client_id: e.target.value })}
                          />
                        </label>
                        <label className="field inline">
                          <span className="field-label">client_secret</span>
                          <input
                            className="input mono"
                            type="password"
                            value={form.auth_client_secret}
                            onChange={(e) => setForm({ ...form, auth_client_secret: e.target.value })}
                          />
                        </label>
                        <label className="field inline">
                          <span className="field-label">scope（可选）</span>
                          <input
                            className="input mono"
                            value={form.auth_scope}
                            onChange={(e) => setForm({ ...form, auth_scope: e.target.value })}
                          />
                        </label>
                      </div>
                    )}

                    <div className="field-label" style={{ marginTop: 4 }}>HTTP 请求方案（所有接口共享）</div>
                    <div className="query-row">
                      <label className="field inline">
                        <span className="field-label">超时（毫秒）</span>
                        <input
                          className="input mono"
                          value={form.req_timeout_ms}
                          onChange={(e) => setForm({ ...form, req_timeout_ms: e.target.value })}
                        />
                      </label>
                      <label className="field inline">
                        <span className="field-label">请求体编码</span>
                        <select
                          className="input"
                          value={form.req_body_type}
                          onChange={(e) => setForm({ ...form, req_body_type: e.target.value })}
                        >
                          <option value="json">json</option>
                          <option value="form">form（x-www-form-urlencoded）</option>
                        </select>
                      </label>
                    </div>
                    <div className="query-row">
                      <label className="field inline">
                        <span className="field-label">默认请求头（JSON 对象）</span>
                        <textarea
                          className="textarea mono"
                          rows={2}
                          placeholder={'{\n  "X-Tenant": "acme"\n}'}
                          value={form.req_headers}
                          onChange={(e) => setForm({ ...form, req_headers: e.target.value })}
                        />
                      </label>
                      <label className="field inline">
                        <span className="field-label">固定 query 参数（JSON 对象）</span>
                        <textarea
                          className="textarea mono"
                          rows={2}
                          placeholder={'{\n  "lang": "zh-CN"\n}'}
                          value={form.req_query}
                          onChange={(e) => setForm({ ...form, req_query: e.target.value })}
                        />
                      </label>
                    </div>

                    <div className="form-actions" style={{ justifyContent: 'flex-start' }}>
                      <button
                        className="btn ghost sm"
                        type="button"
                        disabled={busy === 'preview'}
                        onClick={runPreview}
                      >
                        {busy === 'preview' ? <Spinner text="解析中" /> : '解析预览接口'}
                      </button>
                      <span className="cell-sub">解析不落库；保存后自动同步，把接口写成工具（能力名 mcp:&lt;命名空间&gt;__&lt;接口&gt;）</span>
                    </div>

                    {proxyPreview && (
                      <div className="block" style={{ maxHeight: 260, overflow: 'auto' }}>
                        <div className="muted" style={{ marginBottom: 6 }}>
                          {proxyPreview.title || '未命名文档'} {proxyPreview.version ? `· ${proxyPreview.version}` : ''} · {proxyPreview.operations?.length ?? 0} 个接口 · 生效地址 <span className="mono">{proxyPreview.base_url}</span>
                        </div>
                        {(proxyPreview.warnings || []).map((w) => (
                          <div key={w} className="cell-sub" style={{ color: '#b45309' }}>⚠ {w}</div>
                        ))}
                        <table className="table">
                          <thead>
                            <tr><th>方法</th><th>路径</th><th>工具名</th><th>说明</th></tr>
                          </thead>
                          <tbody>
                            {(proxyPreview.operations || []).slice(0, 200).map((op) => (
                              <tr key={op.name}>
                                <td><Badge tone="violet">{op.method}</Badge></td>
                                <td className="mono">{op.path}</td>
                                <td className="mono">{op.name}</td>
                                <td className="ellipsis" title={op.summary || op.description}>
                                  {op.summary || op.description || '—'}
                                  {op.deprecated ? ' （已废弃）' : ''}
                                </td>
                              </tr>
                            ))}
                          </tbody>
                        </table>
                      </div>
                    )}
                  </>
                ) : form.transport === 'http' ? (
                  <>
                    <label className="field">
                      <span className="field-label">Endpoint（Streamable HTTP）</span>
                      <input
                        className="input mono"
                        placeholder="https://api.githubcopilot.com/mcp/"
                        value={form.endpoint}
                        onChange={(e) => setForm({ ...form, endpoint: e.target.value })}
                      />
                    </label>
                    <label className="field">
                      <span className="field-label">请求头模板（JSON 对象，支持 ${'{ENV}'} 占位）</span>
                      <textarea
                        className="textarea mono"
                        rows={3}
                        placeholder={'{\n  "Authorization": "Bearer ${GITHUB_TOKEN}"\n}'}
                        value={form.headers}
                        onChange={(e) => setForm({ ...form, headers: e.target.value })}
                      />
                    </label>
                  </>
                ) : (
                  <>
                    <div className="query-row">
                      <label className="field inline">
                        <span className="field-label">命令（可执行文件）</span>
                        <input
                          className="input mono"
                          placeholder="npx"
                          value={form.command}
                          onChange={(e) => setForm({ ...form, command: e.target.value })}
                        />
                      </label>
                    </div>
                    <label className="field">
                      <span className="field-label">参数（一行一个）</span>
                      <textarea
                        className="textarea mono"
                        rows={3}
                        placeholder={'-y\n@modelcontextprotocol/server-filesystem\n/tmp'}
                        value={form.args}
                        onChange={(e) => setForm({ ...form, args: e.target.value })}
                      />
                    </label>
                    <label className="field">
                      <span className="field-label">环境变量（JSON 对象，支持 ${'{ENV}'} 展开）</span>
                      <textarea
                        className="textarea mono"
                        rows={3}
                        placeholder={'{\n  "GITHUB_TOKEN": "${GITHUB_TOKEN}"\n}'}
                        value={form.env}
                        onChange={(e) => setForm({ ...form, env: e.target.value })}
                      />
                    </label>
                  </>
                )}

                <label className="field">
                  <span className="field-label">描述（参与向量化，建议写清能力边界）</span>
                  <textarea
                    className="textarea"
                    rows={2}
                    value={form.description}
                    onChange={(e) => setForm({ ...form, description: e.target.value })}
                  />
                </label>

                <div className="form-actions">
                  <button
                    className="btn primary sm"
                    type="button"
                    onClick={submitServer}
                    disabled={!form.name || busy === 'save'}
                  >
                    {busy === 'save' ? <Spinner text="保存中" /> : form.id ? '保存修改' : '创建服务'}
                  </button>
                  <label className="field inline" style={{ flexDirection: 'row', alignItems: 'center', gap: 6 }}>
                    <input
                      type="checkbox"
                      checked={form.enabled}
                      onChange={(e) => setForm({ ...form, enabled: e.target.checked })}
                    />
                    <span className="field-label">启用（启用后每次重启会按配置重连）</span>
                  </label>
                  {form.id && (
                    <button
                      className="btn ghost sm"
                      type="button"
                      onClick={() => {
                        setForm(emptyForm());
                        setShowForm(false);
                      }}
                    >
                      取消编辑
                    </button>
                  )}
                </div>
              </div>
              </FormDrawer>
            )}
          </Panel>

          {detail && (
            <Panel
              title={`服务详情 · ${detail.name}`}
              desc={detail.description || '无描述'}
              actions={
                <>
                  <Badge tone={transportTone(detail.transport)}>{detail.transport}</Badge>
                  <button className="btn ghost sm" type="button" onClick={() => openToolsOf(detail)}>
                    查看工具 ({detail.tool_count ?? 0})
                  </button>
                </>
              }
            >
              <div className="grid-2 align-start">
                <div className="kv">
                  <div>
                    <span>ID</span>
                    <b className="mono">{detail.id}</b>
                  </div>
                  <div>
                    <span>命名空间</span>
                    <b className="mono">{detail.namespace}</b>
                  </div>
                  <div>
                    <span>连接状态</span>
                    <b>{detail.status?.running ? <Badge tone="ok">运行中</Badge> : <Badge>未连接</Badge>}</b>
                  </div>
                  <div>
                    <span>协议版本</span>
                    <b className="mono">{detail.status?.protocol_version || '—'}</b>
                  </div>
                  <div>
                    <span>服务版本</span>
                    <b className="mono">{detail.status?.server_version || '—'}</b>
                  </div>
                  <div>
                    <span>当前 http.Client</span>
                    <b className="mono">{detail.status?.http_client || '默认（60s，走环境代理）'}</b>
                  </div>
                  <div>
                    <span>最近探活</span>
                    <b className="mono">{formatTime(detail.status?.last_ping_at)}</b>
                  </div>
                  <div>
                    <span>最近同步</span>
                    <b className="mono">{formatTime(detail.status?.last_sync_at)}</b>
                  </div>
                  <div>
                    <span>更新时间</span>
                    <b className="mono">{formatTime(detail.updated_at)}</b>
                  </div>
                </div>

                <div className="form">
                  <div className="field-label">运行时 http.Client（覆盖参数后立即重连，不写库）</div>
                  <div className="query-row">
                    <label className="field inline">
                      <span className="field-label">超时（秒，0 用默认）</span>
                      <input
                        className="input mono"
                        value={client.timeout_seconds}
                        onChange={(e) => setClient({ ...client, timeout_seconds: e.target.value })}
                      />
                    </label>
                    <label className="field inline">
                      <span className="field-label">代理地址（空走环境变量）</span>
                      <input
                        className="input mono"
                        placeholder="http://127.0.0.1:7890"
                        value={client.proxy_url}
                        onChange={(e) => setClient({ ...client, proxy_url: e.target.value })}
                      />
                    </label>
                  </div>
                  <label className="field inline" style={{ flexDirection: 'row', alignItems: 'center', gap: 6 }}>
                    <input
                      type="checkbox"
                      checked={client.insecure_tls}
                      onChange={(e) => setClient({ ...client, insecure_tls: e.target.checked })}
                    />
                    <span className="field-label">跳过 TLS 校验（自签证书的内网服务）</span>
                  </label>
                  <div className="form-actions">
                    <button
                      className="btn primary sm"
                      type="button"
                      onClick={applyClient}
                      disabled={busy === 'client'}
                    >
                      {busy === 'client' ? <Spinner text="应用" /> : '应用并重连'}
                    </button>
                    <span className="muted">只影响当前进程内存中的实例</span>
                  </div>
                  {detail.status?.error_msg && (
                    <Alert type="error">最近一次失败：{detail.status.error_msg}</Alert>
                  )}
                </div>
              </div>
            </Panel>
          )}
        </>
      )}

      {tab === 'tools' && (
        <>
          <Panel
            title="工具清单"
            desc="元数据存 MySQL，向量存 Milvus，热点对象缓存 Redis；停用后语义召回不再命中"
            actions={
              <>
                <select
                  className="input sm"
                  value={filter.mcp_server_id}
                  onChange={(e) => setFilter({ ...filter, mcp_server_id: e.target.value })}
                >
                  <option value="">全部服务</option>
                  {servers.map((s) => (
                    <option key={s.id} value={s.id}>
                      {s.name}
                    </option>
                  ))}
                </select>
                <select
                  className="input sm"
                  value={filter.namespace}
                  onChange={(e) => setFilter({ ...filter, namespace: e.target.value })}
                >
                  <option value="">全部命名空间</option>
                  {namespaces.map((n) => (
                    <option key={n} value={n}>
                      {n}
                    </option>
                  ))}
                </select>
                <select
                  className="input sm"
                  value={filter.vectorized}
                  onChange={(e) => setFilter({ ...filter, vectorized: e.target.value })}
                >
                  <option value="">向量化不限</option>
                  <option value="true">已向量化</option>
                  <option value="false">待向量化</option>
                </select>
                <input
                  className="input sm"
                  placeholder="工具名 / 描述"
                  value={filter.q}
                  onChange={(e) => setFilter({ ...filter, q: e.target.value })}
                  onKeyDown={(e) => e.key === 'Enter' && loadTools()}
                />
                <button className="btn ghost sm" type="button" onClick={loadTools}>
                  <IconSearch size={15} /> 查询
                </button>
              </>
            }
          >
            {tools.length === 0 ? (
              <EmptyState
                icon={IconSearch}
                title="暂无工具"
                desc="先连接服务并点击「同步」，从 tools/list 拉取工具清单"
              />
            ) : (
              <div className="table-wrap">
                <table className="table">
                  <thead>
                    <tr>
                      <th>工具</th>
                      <th>服务 / 命名空间</th>
                      <th>标签</th>
                      <th>状态</th>
                      <th>幂等设置</th>
                      <th>审核设置</th>
                      <th className="num">操作</th>
                    </tr>
                  </thead>
                  <tbody>
                    {toolPg.paged.map((t) => (
                      <tr key={t.id}>
                        <td>
                          <div className="cell-main">{t.display_name || t.tool_name}</div>
                          <div className="cell-sub mono">{t.unique_name}</div>
                          {routeDisplay(t) && (
                            <div className="cell-sub">
                              <Badge tone="violet">{routeDisplay(t).method}</Badge>{' '}
                              <span className="mono">{routeDisplay(t).path}</span>
                            </div>
                          )}
                          {t.description && (
                            <div className="cell-sub ellipsis" title={t.description}>
                              {t.description}
                            </div>
                          )}
                        </td>
                        <td>
                          <div className="cell-main">{t.mcp_server_name || '—'}</div>
                          <div className="cell-sub mono">{t.namespace}</div>
                        </td>
                        <td>
                          {(t.tags || []).length === 0 ? (
                            <span className="muted">—</span>
                          ) : (
                            <div className="badges-row inline">
                              {(t.tags || []).slice(0, 3).map((tag) => (
                                <Badge key={tag}>{tag}</Badge>
                              ))}
                            </div>
                          )}
                        </td>
                        <td>
                          {t.enabled ? <Badge tone="ok">启用</Badge> : <Badge tone="warn">停用</Badge>}{' '}
                          {t.vectorized ? <Badge tone="indigo">已向量化</Badge> : <Badge>待向量化</Badge>}
                        </td>
                        <td>
                          <button
                            type="button"
                            className="btn ghost sm"
                            title="任务重试时是否需要保证幂等，点击设置"
                            onClick={() => openPolicy(t)}
                          >
                            {t.idempotent ? <Badge tone="teal">需要幂等</Badge> : <Badge>不需要</Badge>}
                          </button>
                        </td>
                        <td>
                          <button
                            type="button"
                            className="btn ghost sm"
                            title="Agent 自动调用时是否需要人工审核，点击设置"
                            onClick={() => openPolicy(t)}
                          >
                            {t.require_approval ? <Badge tone="warn">需人工审核</Badge> : <Badge>免审核</Badge>}
                          </button>
                          {t.require_approval && (
                            <div
                              className="cell-sub ellipsis"
                              style={{ maxWidth: 180 }}
                              title={(t.approvers || []).join('、')}
                            >
                              {(t.approvers || []).length > 0
                                ? `审核人：${t.approvers.join('、')}`
                                : '未指定审核人（默认规则）'}
                            </div>
                          )}
                        </td>
                        <td className="num">
                          <button className="btn ghost sm" type="button" onClick={() => openCall(t)}>
                            调用
                          </button>
                          <button
                            className="btn ghost sm"
                            type="button"
                            disabled={busy === `tt-${t.id}`}
                            onClick={() => toggleTool(t)}
                          >
                            {t.enabled ? '停用' : '启用'}
                          </button>
                          <button
                            className="btn danger sm"
                            type="button"
                            disabled={busy === `dt-${t.id}`}
                            onClick={() => deleteTool(t)}
                          >
                            <IconTrash size={14} />
                          </button>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
            <Pagination page={toolPg.page} pages={toolPg.pages} total={toolPg.total} size={toolPg.size} onPage={toolPg.setPage} onSize={toolPg.setSize} />
          </Panel>

          {callTarget && (
            <Panel
              title={`调用 · ${callTarget.unique_name}`}
              desc={callTarget.description || '参数已按 input_schema 生成骨架，可自行修改'}
              actions={
                <>
                  <Badge tone="indigo">{callTarget.namespace}</Badge>
                  <button className="btn ghost sm" type="button" onClick={() => setCallTarget(null)}>
                    关闭
                  </button>
                </>
              }
            >
              <div className="grid-2 align-start">
                <div className="form">
                  <label className="field">
                    <span className="field-label">arguments（JSON 对象）</span>
                    <textarea
                      className="textarea mono"
                      rows={8}
                      value={callArgs}
                      onChange={(e) => setCallArgs(e.target.value)}
                    />
                  </label>
                  <div className="form-actions">
                    <button className="btn primary sm" type="button" onClick={runCall} disabled={busy === 'call'}>
                      {busy === 'call' ? <Spinner text="调用中" /> : '执行调用'}
                    </button>
                    <button
                      className="btn ghost sm"
                      type="button"
                      onClick={() => {
                        setCallArgs(argsSkeleton(callTarget));
                        setCallOut(null);
                      }}
                    >
                      重置参数
                    </button>
                  </div>
                </div>
                <div>
                  <div className="field-label">
                    返回结果
                    {callOut && (
                      <>
                        {' '}
                        {callOut.is_error ? <Badge tone="warn">isError</Badge> : <Badge tone="ok">成功</Badge>}
                        <span className="muted mono"> {callOut.elapsed_ms} ms</span>
                      </>
                    )}
                  </div>
                  {!callOut && <pre className="block mono">尚未调用</pre>}
                  {(callOut?.content || []).map((c, i) => (
                    <pre className="block mono" key={i}>
                      {c.type === 'text' ? c.text : c.data || JSON.stringify(c, null, 2)}
                    </pre>
                  ))}
                  {callOut?.structured && (
                    <pre className="block mono">structuredContent: {callOut.structured}</pre>
                  )}
                  {callOut && (callOut.content || []).length === 0 && !callOut.structured && (
                    <pre className="block mono">（该工具没有返回内容）</pre>
                  )}
                </div>
              </div>
              <details style={{ marginTop: 12 }}>
                <summary className="field-label" style={{ cursor: 'pointer' }}>
                  input_schema
                </summary>
                <pre className="block mono">{prettyJSON(callTarget.input_schema)}</pre>
              </details>
            </Panel>
          )}

          <HistoryPanel
            kind="mcp_call"
            title="MCP 调用历史"
            desc="每次工具调用的参数、结果摘要、耗时与关联任务；失败会记录错误原因"
            emptyTitle="暂无调用记录"
            emptyDesc="调用一次工具后，这里会留下记录；Agent 任务内的调用会带上任务号"
          />
        </>
      )}

      {tab === 'recall' && (
        <Panel
          title="工具语义召回"
          desc="问题向量化 → Milvus 检索 tool_id → Redis / MySQL 补齐详情，等价于 Agent 选工具的第一步"
          actions={
            <>
              <select className="input sm" value={recallNs} onChange={(e) => setRecallNs(e.target.value)}>
                <option value="">全部命名空间</option>
                {namespaces.map((n) => (
                  <option key={n} value={n}>
                    {n}
                  </option>
                ))}
              </select>
              <input
                className="input sm"
                placeholder="自然语言，如：帮我看下这个仓库有哪些未关闭的 issue"
                style={{ minWidth: 320 }}
                value={recallQuery}
                onChange={(e) => setRecallQuery(e.target.value)}
                onKeyDown={(e) => e.key === 'Enter' && runRecall()}
              />
              <button
                className="btn primary sm"
                type="button"
                onClick={runRecall}
                disabled={!recallQuery.trim() || busy === 'recall'}
              >
                {busy === 'recall' ? <Spinner text="召回" /> : '召回'}
              </button>
            </>
          }
        >
          {hits.length === 0 ? (
            <EmptyState icon={IconSearch} title="还没有召回结果" desc="用一句自然语言描述你想做的事" />
          ) : (
            <div className="table-wrap">
              <table className="table">
                <thead>
                  <tr>
                    <th className="num">分数</th>
                    <th>工具</th>
                    <th>服务 / 命名空间</th>
                    <th>命中来源</th>
                    <th className="num">操作</th>
                  </tr>
                </thead>
                <tbody>
                  {hits.map((h) => (
                    <tr key={h.tool?.id || h.tool?.unique_name}>
                      <td className="num mono">{(h.score ?? 0).toFixed(3)}</td>
                      <td>
                        <div className="cell-main">{h.tool?.display_name || h.tool?.tool_name}</div>
                        <div className="cell-sub mono">{h.tool?.unique_name}</div>
                        <div className="cell-sub ellipsis" title={h.tool?.description}>
                          {h.tool?.description}
                        </div>
                      </td>
                      <td>
                        <div className="cell-main">{h.tool?.mcp_server_name || '—'}</div>
                        <div className="cell-sub mono">{h.tool?.namespace}</div>
                      </td>
                      <td>
                        <Badge tone={h.source === 'redis' ? 'teal' : 'indigo'}>{h.source || 'mysql'}</Badge>
                      </td>
                      <td className="num">
                        <button
                          className="btn ghost sm"
                          type="button"
                          disabled={!h.tool?.id}
                          onClick={() => {
                            openCall(h.tool);
                            setTab('tools');
                          }}
                        >
                          调用
                        </button>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </Panel>
      )}

      {/* 工具策略：幂等设置 + 审核设置 */}
      {policyTarget && (
        <FormDrawer
          title={`工具策略 · ${policyTarget.display_name || policyTarget.tool_name}`}
          desc={policyTarget.unique_name}
          onClose={() => setPolicyTarget(null)}
          width="min(620px, 94vw)"
        >
          <div className="stack">
            <div className="perm-sec-title">幂等设置</div>
            <label className="field inline" style={{ flexDirection: 'row', alignItems: 'flex-start', gap: 8 }}>
              <input
                type="checkbox"
                checked={policyForm.idempotent}
                onChange={(e) => setPolicyForm({ ...policyForm, idempotent: e.target.checked })}
              />
              <span>
                <b>任务重试时保证幂等</b>
                <div className="muted" style={{ fontSize: 12, marginTop: 2 }}>
                  开启：任务重试再次调用该工具时，先按「任务 + 工具」判断是否已成功执行过；成功过直接回放上次结果，未执行或执行失败才真正执行。
                  关闭：每次调用都照常执行，不做去重。
                </div>
              </span>
            </label>

            <div className="perm-sec-title">审核设置</div>
            <label className="field inline" style={{ flexDirection: 'row', alignItems: 'flex-start', gap: 8 }}>
              <input
                type="checkbox"
                checked={policyForm.require_approval}
                onChange={(e) =>
                  setPolicyForm({
                    ...policyForm,
                    require_approval: e.target.checked,
                    approvers: e.target.checked ? policyForm.approvers : [],
                  })
                }
              />
              <span>
                <b>Agent 自动调用时需要人工审核</b>
                <div className="muted" style={{ fontSize: 12, marginTop: 2 }}>
                  开启后 Agent 任务自动调用该工具会挂起等待审核人批准；会话内 Agent 自动调用将被阻止，需人工确认。
                </div>
              </span>
            </label>

            {policyForm.require_approval && (
              <>
                <div className="field-label">审核人（可多选，仅名单内用户可批准；不选则按默认规则：请求人 / 管理员）</div>
                {policyForm.approvers.length > 0 && (
                  <div className="badges-row" style={{ flexWrap: 'wrap', gap: 6 }}>
                    {policyForm.approvers.map((name) => (
                      <button
                        key={name}
                        type="button"
                        className="btn ghost sm"
                        title="移除审核人"
                        onClick={() => toggleApprover(name)}
                      >
                        {name} ×
                      </button>
                    ))}
                  </div>
                )}
                <div style={{ display: 'flex', flexDirection: 'column', gap: 4, maxHeight: 220, overflow: 'auto' }}>
                  {policyUsers.map((u) => {
                    const checked = policyForm.approvers.some((a) => a.toLowerCase() === u.username.toLowerCase());
                    return (
                      <label key={u.username} style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                        <input type="checkbox" checked={checked} onChange={() => toggleApprover(u.username)} />
                        <span>{u.display_name || u.username}</span>
                        <span className="mono muted">({u.username})</span>
                      </label>
                    );
                  })}
                  {policyUsers.length === 0 && (
                    <span className="muted">未加载到用户列表，可先保存，稍后再设置审核人。</span>
                  )}
                </div>
              </>
            )}

            <div className="form-actions">
              <button className="btn primary sm" type="button" onClick={savePolicy} disabled={busy === 'policy'}>
                {busy === 'policy' ? <Spinner text="保存中" /> : '保存策略'}
              </button>
              <button className="btn ghost sm" type="button" onClick={() => setPolicyTarget(null)}>
                取消
              </button>
            </div>
          </div>
        </FormDrawer>
      )}

      {/* 可使用人员：默认只有归属人可用，可共享给当前租户内其他用户 */}
      {shareTarget && (
        <FormDrawer
          title={`可使用人员 · ${shareTarget.name}`}
          desc="默认只有创建人可用；共享后同租户用户可在工具目录中看到并调用该服务的工具，但不能修改/删除/再共享"
          onClose={() => setShareTarget(null)}
          width="min(620px, 94vw)"
        >
          <div className="stack">
            <div className="detail-meta">
              <Badge tone="default">归属人</Badge>
              <span className="mono">{shareTarget.owner_id || 'default'}</span>
              <Badge tone="teal">租户</Badge>
              <span className="mono">{shareTarget.tenant_id || 'public'}</span>
            </div>
            {shareError && <Alert tone="error">{shareError}</Alert>}
            <div className="perm-sec-title">已共享用户</div>
            {shares.length === 0 ? (
              <p className="muted">尚未共享给其他人。</p>
            ) : (
              <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                {shares.map((s) => (
                  <div key={s.username} style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                    <span className="mono" style={{ flex: 1 }}>{s.username}</span>
                    <Badge tone="default">{s.action}</Badge>
                    <button className="btn danger sm" type="button" onClick={() => revokeShare(s.username)}>撤销</button>
                  </div>
                ))}
              </div>
            )}
            <div className="perm-sec-title">添加用户</div>
            <div style={{ display: 'flex', gap: 8 }}>
              <select className="input" style={{ flex: 1 }} value={sharePick} onChange={(e) => setSharePick(e.target.value)}>
                <option value="">选择当前租户内用户…</option>
                {shareUsers
                  .filter((u) => u.username !== shareTarget.owner_id && !shares.some((s) => s.username === u.username))
                  .map((u) => (
                    <option key={u.username} value={u.username}>
                      {u.display_name || u.username} ({u.username})
                    </option>
                  ))}
              </select>
              <button className="btn primary sm" type="button" disabled={!sharePick} onClick={grantShare}>共享</button>
            </div>
            <p className="muted" style={{ marginTop: -4 }}>
              只能共享给当前租户成员名册中启用的用户；其他租户的用户无法被添加。
            </p>
          </div>
        </FormDrawer>
      )}
    </div>
  );
}

function prettyJSON(raw) {
  if (!raw) return '（无）';
  const data = safeParse(raw);
  return data ? JSON.stringify(data, null, 2) : raw;
}
