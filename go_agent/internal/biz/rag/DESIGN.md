# RAG 业务设计说明

> 代码位置：`internal/biz/rag`　入口：`internal/service/rag_service.go`（`/api/*`）
> 相关文档：[GraphRAG 设计说明](./graphrag/DESIGN.md)

## 1. 定位与职责

`rag` 包是 RAG 的**用例层**（Kratos DDD 的 biz）：编排「分块 → 向量化 → 入库 → 检索 → 生成 → 缓存」全链路，
本身**不 import 任何具体实现**，只依赖 `ports.go` 中的接口。具体存储、模型调用分别在 `internal/data` 与 `biz/embedder|llm|prompt` 中实现，由 wire 注入。

两条并行业务线：

| 业务线 | 入口 | 存储 | 检索方式 |
| --- | --- | --- | --- |
| 向量 RAG（主线路） | `POST /api/ingest`、`POST /api/query` | Milvus 分块集合 + MySQL 元数据 + Redis 缓存 | BM25 + Dense 混合检索（RRF 融合） |
| GraphRAG（图谱线路） | `POST /api/graph/ingest`、`POST /api/graph/query` | Milvus 图实体/关系集合（子包 `graphrag` 负责） | 实体向量召回 + 关系多跳扩展 |

`mode` 字段（`rag` | `graph` | `both`）决定同一篇文档走哪条线路；`Ingest`、`DeleteDoc` 对三者统一入口。
`both` 为双索引：先向量、后图谱，任一阶段失败都不影响另一侧已写入的索引（见 §4.1）。

## 2. 组件与依赖

```
RagService (service)
   │
   ▼
Rag (biz/rag)  ──────────────► graphrag.Service (biz/rag/graphrag)
   │  ChunkStore    → internal/data/milvusdb/repo.ChunkStore   (Milvus: BM25 + Dense)
   │  DocumentRepo  → internal/data/db/repo.DocumentRepo        (MySQL: rag_documents)
   │  AnswerCache   → internal/data/redis.CacheAnswer           (Redis: rag:ans:*)
   │  Locker        → internal/data/redis (SET NX)              (Redis: rag:lock:ingest:*)
   │  Embedder      → biz/embedder                              (Ollama bge-m3 / 云端兼容接口)
   │  Chatter       → biz/llm.Manager                           (多数据源路由 + 故障切换)
   │  Prompter      → biz/prompt                                (MySQL 模板 + Redis 生效版本)
   ▼
loader (pkg/loader)：pdf/docx/xlsx/md/txt… 文本抽取
```

三条外置依赖的边界：**Milvus 存向量与原文分块**、**MySQL 存文档元数据（权威数据源）**、**Redis 存问答缓存与入库锁**。

## 3. 关键数据结构

`Document`（MySQL `rag_documents`，文档管理以它为准）：

| 字段 | 说明 |
| --- | --- |
| `doc_id` | 业务主键；未传时接口用文件名（去扩展名）或时间戳生成 |
| `source` | 来源展示名（通常为原始文件名） |
| `mode` | `rag`（仅向量）/ `graph`（仅图谱）/ `both`（双索引） |
| `status` | `ready` / `failed`（失败也落库，便于前端排查；双索引部分成功降级后仍为 `ready`） |
| `chars` / `chunks` / `entities` / `relations` | 规模统计 |
| `checksum` | `sha256(mode + "|" + text)`，用于幂等去重（降级时按**有效模式**重算） |
| `space_id` | 所属知识空间（V2）；检索白名单优先按空间授权计算 |
| `scope` / `user_id` / `tenant_id` | 三层知识作用域与隔离键（空间集合之外兜底） |

`rag_doc_texts`（`DocumentTextPO`，`doc_id` 主键 + `text longtext`）：入库时保存**清洗后的正文**，
只服务于「补建索引」——仅图谱文档在 Milvus 里没有分块可取，必须靠这份原文重放分块。

`Hit`（检索命中）、`Answer`（问答结果：`answer` + `citations` + `cached`）见 `ports.go`。

## 4. 流程一：文档入库（`POST /api/ingest`，mode=rag）

```mermaid
sequenceDiagram
    autonumber
    participant C as Client(前端/接口)
    participant S as RagService
    participant R as Rag(用例)
    participant L as Locker(Redis)
    participant DB as DocumentRepo(MySQL)
    participant K as Chunker
    participant E as Embedder
    participant M as ChunkStore(Milvus)
    participant A as AnswerCache(Redis)

    C->>S: POST /api/ingest {doc_id, source, text, mode}
    S->>S: 参数校验 / 默认值（mode=rag, doc_id=文件名或时间戳）
    S->>R: Ingest(ctx, docID, source, mode, text)
    R->>R: TrimSpace 校验非空

    R->>L: TryLock("rag:lock:ingest:{docID}", ttl=10m)
    alt 未拿到锁
        L-->>R: false
        R-->>S: error "文档正在入库中"
        S-->>C: 409/500 提示稍后重试
    else 拿到锁
        R->>R: checksum = sha256(mode|text)
        R->>DB: Get(docID)
        alt 内容/模式未变且 status=ready
            DB-->>R: Document(checksum 相同)
            R-->>S: IngestResult{Deduped:true}
            S-->>C: 200（跳过向量化）
        else 新文档或内容变更
            R->>K: Chunk(text)
            K-->>R: []chunk（按段落/句子递归切分，带重叠）
            loop 每批 embedBatch=32 块
                R->>E: Embed(chunks[i:end])
                E-->>R: [][]float32
                R->>M: Insert(docID, source, chunks, vectors)
                M-->>R: ok
            end
            alt 任一批次失败
                R->>DB: Upsert(status=failed)
                R-->>S: error
            else 全部成功
                R->>DB: Upsert(status=ready, chunks, checksum)
                R->>A: Invalidate() 清空全部问答缓存
                R-->>S: IngestResult{chunks, duration}
                S-->>C: 200
            end
        end
        R->>L: Unlock(lockKey)（defer 保证释放）
    end
```

要点：

1. **并发保护**：同一 `doc_id` 用 Redis 锁串行化，避免重复写入造成 Milvus 里出现重复分块。
2. **幂等去重**：`checksum` 命中且状态 `ready` 时直接返回 `deduped=true`，不消耗 embedding 与 Milvus 写入。
3. **分批写入**：`embedBatch`（默认 32）控制单次 embedding 请求体积，也限制 Milvus 单次 insert 大小。
4. **失败可见**：入库失败会写 `status=failed` 的元数据记录，前端文档列表能看到，不会出现「查不到原因的空失败」。
5. **缓存失效**：文档变化后清空全部问答缓存（`rag:ans:*`），避免旧答案继续命中。

上传文件的路径 `POST /api/upload`：`loader.ExtractReader` 抽取文本 → `IngestReader` → 走同一 `Ingest`；
`POST /api/extract` 只解析不入库，用于前端预览/编辑。

### 4.1 双索引（`mode=both`）与部分成功降级

```text
both 入库：
  1. 写向量（读旧主键 → 写新版本 → 删旧主键）
  2. 写图谱（graphrag.Service.Ingest：先摘本文档旧引用，再写新实体/关系）
  3. 两侧都成功 → mode=both, status=ready
     ├─ 向量失败            → status=failed（旧版本原样保留），返回错误
     └─ 图谱失败、向量已就绪 → 降级 mode=rag, status=ready, 返回 graph_error
```

- **为什么先向量后图谱**：向量化快、失败面小，先让文档「可检索」；图谱要多次调 LLM，
  即使失败也不能把一篇已经可用的文档打成「失败」。
- **降级的语义**：保留向量索引 → `mode` 改为 `rag` → `status=ready` → `graph_error` 告知原因；
  `checksum` 按有效模式重算，否则下次入库会因 `sha256("both|text") ≠ sha256("rag|text")` 反复重灌。
- **降级后仍可修复**：原文照常落 `rag_doc_texts`，前端「补图谱」调 `SyncDocIndex` 即可补齐并升回 `both`。
- **不重复清理**：两个分支都不做「模式切换清理」——另一侧产物马上会被重写，删掉纯属浪费；
  只有「单纯切换模式」（`rag ↔ graph`）才清对面。

## 5. 流程二：问答（`POST /api/query`）

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant S as RagService
    participant R as Rag(用例)
    participant A as AnswerCache(Redis)
    participant E as Embedder
    participant M as ChunkStore(Milvus)
    participant P as Prompter(MySQL+Redis)
    participant G as Chatter(LLM)

    C->>S: POST /api/query {question, filter}
    S->>R: Query(ctx, question, filter)
    R->>R: key = "rag:ans:" + sha256(question + "\x00" + filter)[:12]

    R->>A: GetAnswer(key)
    alt 命中
        A-->>R: Answer（标记 Cached=true）
        R-->>C: 200（跳过检索与 LLM）
    else 未命中
        R->>E: EmbedOne(question)
        E-->>R: qvec
        R->>M: HybridSearch(question, qvec, topK=10, filter)
        Note over M: BM25(sparse) 与 Dense 各取 topK<br/>再用 RRF(k=60) 融合排序
        M-->>R: []Hit（带 score）
        R->>R: 截断到 topN=5，拼上下文 "[i] (来源: xxx)\n文本"
        R->>P: Render("rag.qa.system")
        P-->>R: systemPrompt（Redis 生效版本 → MySQL → 内置）
        R->>P: Render("rag.qa.user", {context, question})
        P-->>R: userPrompt
        R->>G: Chat(system, user)
        G-->>R: answer（多数据源失败自动切换，最终回落 config.yaml）
        R->>A: PutAnswer(key, Answer{answer, citations}, ttl=300s)
        R-->>C: 200 {answer, citations[], cached:false}
    end
```

要点：

1. **缓存键包含 filter**：不同过滤条件（如限定 `doc_id`）必须区分，否则会串答案。
2. **混合检索优于单路向量**：BM25 兜住专有名词/编号，Dense 兜住语义近似，RRF 融合避免量纲问题。
3. **提示词三级回落**：`Prompter.Render` 失败（Redis/MySQL 异常）时回落 `prompt.RenderBuiltin`，保证问答不因提示词服务故障而中断。
4. **引用可追溯**：`citations` 直接返回命中分块（含 `doc_id`、`chunk_idx`、`source`），前端可跳原文。

## 6. 流程三：文档删除（`DELETE /api/admin/docs?doc_id=`）

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant R as Rag
    participant M as ChunkStore(Milvus)
    participant GS as graphrag.Service
    participant DB as DocumentRepo(MySQL)
    participant A as AnswerCache(Redis)

    C->>R: DeleteDoc(docID)
    R->>M: DeleteDoc(docID) → 删除该文档全部分块
    M-->>R: deleted_chunks
    R->>GS: DeleteDocGraph(docID)
    Note over GS: 摘掉本文档的引用（prefix=docID#）<br/>引用清空才删行；还有别的来源就改写 refs/freq
    GS-->>R: deleted_entities / deleted_relations 或 error
    R->>DB: Delete(docID)
    R->>A: Invalidate()
    R-->>C: {deleted_chunks, deleted_entities, deleted_relations, graph_warning?}
```

图谱清理失败**不阻断**删除主流程：分块与元数据必须删干净，图谱残留以 `graph_warning` 字段返回，便于事后补偿。

## 7. 其他用例

| 方法 | 说明 |
| --- | --- |
| `Retrieve` | 只检索不生成（给上层做自定义拼装/调试） |
| `GraphQuery` / `GraphStats` | 转发到 `graphrag.Service`，答案文本复用同一 Redis 缓存通道（key 前缀 `graph\|`） |
| `ListDocs` / `Stats` / `Info` | 管理面：文档列表、规模统计、运行参数（embed 模型/维度、LLM 模型、topK/topN、ttl） |
| `Formats` / `MaxUploadSize` / `DescribeFile` | 由 `pkg/loader` 提供的能力透出，供前端 accept 与提示 |
| `DocContent` / `DocGraph` | 文档详情：原文分块 / 图谱实体关系（见 §7.1） |
| `IngestUrl` | 在线 URL 导入：抓取 + HTML 清洗后走 `IngestDocument`（见 §7.2） |
| `SyncDocIndex` | 补建缺失索引，补齐后升级 `both`（见 §7.3） |

### 7.1 文档详情：`DocContent` / `DocGraph`

```text
GET /api/docs/{doc_id}/content?limit=
  ├─ repo.Get(docID)                  → 404 若不存在
  ├─ visibleDocIDs(ctx.UserID)        → 不可见按「无权」拒绝（与检索同一道闸）
  ├─ store.GetTexts(doc_id == docID)  → 原文分块（与检索命中同源，弹层片段 = 问答引用）
  └─ graph.DocGraph(docID, limit)     → 图谱实体/关系（mode 不含图谱时返回空集）
```

- **为什么原文取自 Milvus 而不是 MySQL**：弹层里要看到的就是检索会命中的那份分块，
  两者同源才不会出现「弹层里有一段、问答引用却找不到」。
- **`DocGraph` 的过滤方式**：Milvus 图集合没有 `doc_id` 列，只能全量扫描后按
  `chunk_refs` 前缀（`docID#`）客户端过滤（`refScanLimit=16384`）；后续若图集合加标量列可下推。
- 返回空集 ≠ 报错：仅向量文档、或图谱抽取失败降级的文档，前端展示「缺少图谱内容」空态 + 补建引导。

### 7.2 当前项目的清洗边界：写这条的目的是别重复造轮子

| 环节 | 实现位置 | 做什么 |
| --- | --- | --- |
| 编码归一 | `pkg/loader.decodeText` | UTF-16 BOM 解码 → 合法 UTF-8 → GB18030 → U+FFFD 兜底 |
| 结构化抽取后校验 | `pkg/loader.sanitizeText` | 只替换非法字节，不整串转码 |
| 格式规整 | `pkg/loader.normalizeText` | CRLF 统一、行尾空白、连续空行最多 1 个 |
| HTML → 纯文本 | `biz/rag/url.go:htmlToText` | 删 script/style/head/注释、块级转换行、实体解码 |
| 分块 | `biz/rag/chunker.go` | 递归分隔符 + 600/100 重叠，按 rune 计数 |

新增来源时只需要产出「合法 UTF-8 的纯文本」，下游 `Chunker` 与两条索引都不用改。

### 7.3 索引同步：`SyncDocIndex`

幂等入口，语义是「缺哪种补哪种」，不重灌已有的那一侧：

| 现状 `mode` | 动作 | 原文来源 | 结果 |
| --- | --- | --- | --- |
| `rag` | 补图谱 | Milvus 分块按 `chunk_idx` 排序拼接（上限 1 万块） | `both` |
| `graph` | 补向量 | `rag_doc_texts`（入库时保存的清洗后正文） | `both` |
| `both` | 无操作 | — | `deduped=true` |

- 权限：与覆盖入库同一道闸 `CanWriteDoc`；`status != ready` 直接拒绝（先处理失败原因）。
- 失败不改文档状态——缺的还是缺，可以重试；补图谱失败不会动已有向量。
- 历史仅图谱文档若没有 `rag_doc_texts` 行（本功能上线前入库），明确提示删除后按双索引重新入库。
- 补齐后 `Upsert(mode=both)` 并 `Invalidate` 缓存。

### 7.4 入库进度：`progress.go`

- `IngestProgressStore`：进程内 `map[progress_id]*progressEntry`（带锁），单实例足够；
  多实例部署需换 Redis（结构已按 key-value 预留）。
- `WithIngestProgress(ctx, id)` 把进度 ID 绑进 ctx；`ReportProgress(ctx, step, detail)` 上报，
  未绑定 ID 时自动 no-op，业务代码不需要判空。
- `FinishIngestProgress(ctx, err)` 收尾：成功写 `done`；失败**保留最后阶段**并附错误，
  前端据此把失败步骤标红而不是整条进度消失。
- 阶段：`fetch / parse / clean / chunk / embed / milvus / graph / done`；前端 700ms 轮询
  `GET /api/v2/ingest-progress?id=`，避免为进度改流式 RPC。
- 防膨胀：条目超过 1024 时清理已完成的旧条目。

## 8. 参数（`configs/config.yaml` → `data.rag`）

| 参数 | 默认 | 作用 |
| --- | --- | --- |
| `topK` | 10 | 混合检索召回条数 |
| `topN` | 5 | 送入 LLM 的引用条数上限 |
| `maxChunk` | 600 | 单块最大字符数（按 rune 计数，中文安全） |
| `overlap` | 100 | 相邻块重叠字符数（尽量从句子边界起） |
| `cacheTTL` | 300s | 问答缓存有效期 |
| `embedBatch` | 32 | 单次 embedding 的块数 |
| `graphTopK/hops/maxEdges/maxEntities/maxRelations` | 8/2/200/10/8 | GraphRAG 参数，见子包文档 |

## 9. 失败与一致性

- **入库部分失败**：已写入的批次不回滚（Milvus 无跨批事务）。分块主键是 autoID，重复
  入库只会新增行，所以 `Ingest` 的顺序固定为「读旧主键 → 写新版本 → 删旧主键」：
  写新失败则旧版本原样保留（只把 `status` 落 `failed`），删旧失败只是留下重复，
  下次内容变化时 `IDsOfDoc` 会把它们一并列出并清掉。重试直接再调一次 `Ingest` 即可，
  不需要先 `DeleteDoc`。
- **元数据与向量不一致**：以 MySQL `status` 为准；`status=ready` 才认为向量完整。
- **双索引部分成功**：`mode=both` 时图谱失败不整篇回滚——向量保留、`mode` 降级 `rag`、
  `status=ready`、`graph_error` 说明原因（见 §4.1）。「就绪」在这里的含义是
  「至少一种索引可用」，缺的那一侧由 `SyncDocIndex` 补。
- **缓存一致性**：入库/删除都会 `Invalidate` 全量缓存（简单可靠，代价是命中率短时下降）。
- **启动自愈**：`NewRag` 会调用 `ChunkStore.EnsureCollection`（不存在则建，缺索引则补），失败直接阻断启动，避免带病运行。

## 10. 扩展点

| 想改什么 | 改哪里 |
| --- | --- |
| 换 embedding 模型 | `biz/embedder`（接口不变，`Dim()` 变化需重建集合） |
| 换向量库/加 rerank | 实现 `ChunkStore`，在 `HybridSearch` 内加 reranker |
| 调分块策略 | `chunker.go`（分隔符优先级、重叠策略） |
| 调提示词 | 管理端 `/api/prompts`，key：`rag.qa.system` / `rag.qa.user` |
| 加检索后处理（去重/MMR） | `Rag.Retrieve` 与 `Query` 截断之间 |
