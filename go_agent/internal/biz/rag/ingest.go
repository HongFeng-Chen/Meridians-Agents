package rag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go_agent/internal/biz/prompt"
	"go_agent/internal/biz/space"
	"go_agent/internal/pkg/identity"
	"go_agent/internal/pkg/loader"
	"go_agent/internal/pkg/principal"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// IngestInput 一次入库的完整参数。
//
// Scope 决定入库后谁能看见："" 等价于 user（个人私有），见 scope.go。
// SpaceID 指定目标知识空间：非空时要求对空间有管理权，文档挂到该空间
// （空间成员按空间授权可见）；留空按 scope 落到对应保留空间。
type IngestInput struct {
	DocID   string
	Source  string
	Mode    string // rag | graph | both
	Text    string
	Scope   string // system | tenant | user
	SpaceID string // 目标知识空间（可选）
}

// Ingest 入库一篇文本（个人作用域的简写，保持既有调用点不变）
func (r *Rag) Ingest(ctx context.Context, docID, source, mode, text string) (*IngestResult, error) {
	return r.IngestDocument(ctx, IngestInput{DocID: docID, Source: source, Mode: mode, Text: text})
}

// IngestDocument 入库一篇文本：分块 -> embedding -> Milvus -> MySQL 元数据 -> 清缓存
func (r *Rag) IngestDocument(ctx context.Context, in IngestInput) (*IngestResult, error) {
	start := time.Now()
	p, release, err := r.prepareIngest(ctx, in)
	if err != nil {
		return nil, err
	}
	defer release()

	// 内容未变化则跳过重复向量化（MySQL 元数据判定）
	prev, err := r.loadPrevForOverwrite(ctx, p)
	if err != nil {
		return nil, err
	}
	if dedup := dedupResult(p, prev, start); dedup != nil {
		return dedup, nil
	}

	res := &IngestResult{DocID: p.docID, Source: p.source, Mode: p.mode, Chars: len([]rune(p.text))}
	ReportProgress(ctx, "clean", "文档清洗完成（"+fmt.Sprint(len([]rune(p.text)))+" 字符）")

	// 索引写入顺序：先向量、后图谱。
	// 向量化快、失败面小，先让文档「可检索」；图谱抽取要多次调用 LLM，
	// 放后面即使失败，也不会让一份已经可用的文档白等。
	//
	// 双索引（both）时两个分支都跑，且都不做「模式切换清理」：
	// 另一侧的索引马上会被重写或本来就该保留。
	if p.mode != ModeGraph {
		if err := r.indexVectors(ctx, p, prev, res); err != nil {
			return nil, err
		}
	}
	if p.mode != ModeVector {
		partial, err := r.indexGraph(ctx, p, prev, res, start)
		if err != nil {
			return nil, err
		}
		if partial {
			return res, nil
		}
	}
	res.Duration = time.Since(start)
	if err := r.persistReady(ctx, p, res); err != nil {
		return nil, err
	}
	return res, nil
}

// ingestParams 归一化后的入库参数（默认值已补齐、归属已固化）。
type ingestParams struct {
	docID    string
	source   string
	mode     string
	text     string
	scope    string
	spaceID  string
	owner    string
	tenant   string
	checksum string
}

// prepareIngest 归一化入参、校验作用域与目标空间管理权，并拿到文档级入库锁。
// 返回的 release 负责解锁，调用方 defer 调用。
func (r *Rag) prepareIngest(ctx context.Context, in IngestInput) (*ingestParams, func(), error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return nil, nil, fmt.Errorf("文本为空")
	}
	// 作用域先归一化再校验权限：非法取值不该以「降级为私有」的方式静默成功
	scope, err := NormalizeScope(in.Scope)
	if err != nil {
		return nil, nil, err
	}
	if !CanWriteScope(ctx, scope) {
		return nil, nil, fmt.Errorf("%w：%s 作用域的知识需要%s", ErrScopeForbidden, scope, scopeHint(scope))
	}
	docID := in.DocID
	if docID == "" {
		docID = "doc-" + time.Now().Format("20060102150405")
	}
	source := in.Source
	if source == "" {
		source = docID
	}
	mode, err := NormalizeMode(in.Mode)
	if err != nil {
		return nil, nil, err
	}
	spaceID, err := r.resolveIngestSpace(ctx, scope, in.SpaceID)
	if err != nil {
		return nil, nil, err
	}
	// 同一文档并发入库只允许一个（Redis 锁）
	lockKey := IngestLockKey(docID)
	ok, err := r.locker.TryLock(ctx, lockKey, 10*time.Minute)
	if err != nil {
		return nil, nil, fmt.Errorf("获取入库锁: %w", err)
	}
	if !ok {
		return nil, nil, fmt.Errorf("文档 %s 正在入库中，请稍后重试", docID)
	}
	release := func() { _ = r.locker.Unlock(ctx, lockKey) }
	sum := sha256.Sum256([]byte(mode + "|" + text))
	// 归属：入库时固化，检索时按 (作用域, 租户, 用户) 过滤。
	// 认证未启用时 = (user, public, default)，与历史数据同一作用域。
	return &ingestParams{
		docID:    docID,
		source:   source,
		mode:     mode,
		text:     text,
		scope:    scope,
		spaceID:  spaceID,
		owner:    identity.UserID(ctx),
		tenant:   identity.TenantID(ctx),
		checksum: hex.EncodeToString(sum[:]),
	}, release, nil
}

// resolveIngestSpace 解析目标知识空间：显式指定时要求对空间有管理权
// （挂进空间 = 空间成员可见，属于管理动作）；未指定按 scope 落到保留空间，
// 行为与历史版本一致。
func (r *Rag) resolveIngestSpace(ctx context.Context, scope, raw string) (string, error) {
	spaceID := strings.TrimSpace(raw)
	if spaceID == "" {
		return space.ScopeToSpaceID(scope, identity.TenantID(ctx), identity.UserID(ctx)), nil
	}
	if r.spaceAccess == nil {
		return "", fmt.Errorf("%w：空间体系未启用，不能指定目标空间", ErrScopeForbidden)
	}
	can, err := r.spaceAccess.CanManage(ctx, principal.From(ctx), spaceID)
	if err != nil {
		return "", fmt.Errorf("校验目标空间: %w", err)
	}
	if !can {
		return "", fmt.Errorf("%w：对知识空间 %s 无管理权，不能往里放文档", ErrScopeForbidden, spaceID)
	}
	return spaceID, nil
}

// loadPrevForOverwrite 读取同 docID 的旧文档并做隔离校验：
// doc_id 全局唯一，属于别人（或别的作用域）的文档不允许覆盖/复用。
// 这里按「文档既有作用域」判定而不是按本次请求的作用域，
// 否则任何人都能把别人的私有文档重灌成自己的 system 知识。
func (r *Rag) loadPrevForOverwrite(ctx context.Context, p *ingestParams) (*Document, error) {
	old, err := r.repo.Get(ctx, p.docID)
	if err != nil || old == nil {
		return nil, nil
	}
	if !CanWriteDoc(ctx, old) {
		return nil, fmt.Errorf("文档标识 %q 已被其他作用域或用户占用，请换一个文件名或 doc_id", p.docID)
	}
	return old, nil
}

// dedupResult 内容与归属均未变化时直接复用旧索引结果（跳过重复向量化与图谱抽取）。
func dedupResult(p *ingestParams, prev *Document, start time.Time) *IngestResult {
	if prev == nil || prev.Status != "ready" {
		return nil
	}
	if prev.Checksum != p.checksum || prev.Mode != p.mode || prev.Scope != p.scope || prev.SpaceID != p.spaceID {
		return nil
	}
	return &IngestResult{
		DocID: p.docID, Source: p.source, Mode: p.mode, Chars: len([]rune(p.text)),
		Chunks: prev.Chunks, Entities: prev.Entities, Relations: prev.Relations,
		Deduped: true, Duration: time.Since(start),
	}
}

// indexVectors 写入向量索引：先记下旧版本主键，再写新版本，最后清理旧分块。
// Milvus 主键是 autoID，重新入库只会新增行，不删旧行的话同一 doc 会同时存在多版分块。
func (r *Rag) indexVectors(ctx context.Context, p *ingestParams, prev *Document, res *IngestResult) error {
	oldIDs, err := r.store.IDsOfDoc(ctx, p.docID)
	if err != nil {
		r.saveFailed(ctx, p)
		return fmt.Errorf("读取旧版本分块: %w", err)
	}
	chunks, err := r.ingestVectors(ctx, p.docID, p.source, p.text)
	if err != nil {
		// 新版本没写成功：旧版本原样保留，检索结果不会因此变差
		r.saveFailed(ctx, p)
		return err
	}
	res.Chunks = chunks
	if n, derr := r.store.DeleteByIDs(ctx, oldIDs); derr != nil {
		// 新版本已就位。删不掉只是留下重复：下次内容变化时会连同这批
		// ID 一起被记录并清理（IDsOfDoc 返回的是全量），属于自愈型残留
		log.Warn("[rag] 旧版本分块清理失败，下次入库会自动清掉", "doc", p.docID, "err", derr)
	} else {
		res.Purged = int(n)
	}
	// 只在「纯向量」模式下清理旧图谱：双索引模式下图谱马上就要重写，
	// 这里删掉再建纯属浪费
	if p.mode == ModeVector && prev != nil && prev.Mode == ModeGraph {
		if _, _, gerr := r.graph.DeleteDocGraph(ctx, p.docID); gerr != nil {
			log.Warn("[rag] 模式切换清理旧图谱失败", "doc", p.docID, "err", gerr)
		}
	}
	return nil
}

// indexGraph 写入图谱索引。partial=true 表示双索引模式下向量已就绪、图谱抽取失败，
// 文档已降级为仅向量并置为就绪（见 persistPartialVectorReady）。
func (r *Rag) indexGraph(ctx context.Context, p *ingestParams, prev *Document, res *IngestResult, start time.Time) (partial bool, err error) {
	ReportProgress(ctx, "graph", "图谱抽取中（LLM 逐块抽取实体与关系）")
	// 图谱入库内部先摘掉本文件的旧引用再写新节点（见 graphrag.Service.Ingest）
	ents, rels, err := r.graph.Ingest(ctx, p.docID, p.source, p.text)
	if err != nil {
		if p.mode == ModeBoth && res.Chunks > 0 {
			// 部分成功：向量已经写进去了，不能让一次图谱抽取失败把
			// 整篇文档打成「失败」——保留向量索引，文档降级为仅向量
			// 并置为就绪，之后可以随时用「补图谱」把图谱补齐。
			res.Duration = time.Since(start)
			r.persistPartialVectorReady(ctx, p, res, err)
			return true, nil
		}
		r.saveFailed(ctx, p)
		return false, err
	}
	res.Entities, res.Relations = ents, rels
	// 只在「纯图谱」模式下清理旧分块：双索引模式下分块刚被重写，
	// 删掉会让 RAG 直接查不到这篇文档
	if p.mode == ModeGraph && prev != nil && prev.Mode != ModeGraph && prev.Mode != "" {
		if n, derr := r.store.DeleteDoc(ctx, p.docID); derr != nil {
			log.Warn("[rag] 模式切换清理旧分块失败", "doc", p.docID, "err", derr)
		} else {
			res.Purged = int(n)
		}
	}
	return false, nil
}

// persistPartialVectorReady 双索引部分成功：文档降级为仅向量并置 ready，
// 保留原文以便之后「补图谱」。
func (r *Rag) persistPartialVectorReady(ctx context.Context, p *ingestParams, res *IngestResult, cause error) {
	effMode := ModeVector
	sum := sha256.Sum256([]byte(effMode + "|" + p.text))
	if err := r.repo.Upsert(ctx, &Document{
		DocID: p.docID, UserID: p.owner, TenantID: p.tenant, Scope: p.scope,
		SpaceID: p.spaceID,
		Source:  p.source, Mode: effMode, Status: "ready",
		Chars: res.Chars, Chunks: res.Chunks,
		Checksum: hex.EncodeToString(sum[:]),
	}); err != nil {
		log.Warn("[rag] 部分成功落库失败", "doc", p.docID, "err", err)
	}
	// 原文落库，保证「补图谱」「补向量」都有原文可用
	if ts, ok := r.repo.(DocumentTextStore); ok {
		_ = ts.SaveText(ctx, p.docID, p.text)
	}
	_ = r.cache.Invalidate(ctx)
	res.Mode = effMode
	res.GraphError = cause.Error()
	log.Warn("[rag] 双索引部分成功：向量已就绪，图谱抽取失败", "doc", p.docID, "chunks", res.Chunks, "err", cause)
}

// persistReady 文档元数据落库、保存原文（可选能力）并失效旧答案缓存。
func (r *Rag) persistReady(ctx context.Context, p *ingestParams, res *IngestResult) error {
	if err := r.repo.Upsert(ctx, &Document{
		DocID: p.docID, UserID: p.owner, TenantID: p.tenant, Scope: p.scope,
		SpaceID: p.spaceID,
		Source:  p.source, Mode: p.mode, Status: "ready",
		Chars: res.Chars, Chunks: res.Chunks,
		Entities: res.Entities, Relations: res.Relations,
		Checksum: p.checksum,
	}); err != nil {
		return fmt.Errorf("写入文档元数据: %w", err)
	}
	// 原文落库（可选能力）：「同步索引」把仅图谱文档补建成双索引时，
	// 需要一份原文重放分块；失败只留警告——不影响本次入库结果。
	if ts, ok := r.repo.(DocumentTextStore); ok {
		if terr := ts.SaveText(ctx, p.docID, p.text); terr != nil {
			log.Warn("[rag] 保存文档原文失败，该文档之后无法补建向量索引", "doc", p.docID, "err", terr)
		}
	}
	// 文档变化后旧答案失效
	_ = r.cache.Invalidate(ctx)
	return nil
}

// ingestVectors 分块 + 分批 embedding + 写入 Milvus，返回分块数
func (r *Rag) ingestVectors(ctx context.Context, docID, source, text string) (int, error) {
	ReportProgress(ctx, "chunk", "拆分 chunk 中")
	chunks := r.chunker.Chunk(text)
	if len(chunks) == 0 {
		return 0, fmt.Errorf("未能切分出任何文本块（文本为空？）")
	}
	batches := (len(chunks) + r.embedBatch - 1) / r.embedBatch
	ReportProgress(ctx, "chunk", fmt.Sprintf("拆分完成：%d 块（%d 批）", len(chunks), batches))
	for i := 0; i < len(chunks); i += r.embedBatch {
		end := i + r.embedBatch
		if end > len(chunks) {
			end = len(chunks)
		}
		batchNo := i/r.embedBatch + 1
		ReportProgress(ctx, "embed", fmt.Sprintf("向量化中 %d/%d 批（块 %d-%d）", batchNo, batches, i+1, end))
		vecs, err := r.embed.Embed(ctx, chunks[i:end])
		if err != nil {
			return 0, fmt.Errorf("embed batch %d-%d: %w", i, end, err)
		}
		ReportProgress(ctx, "milvus", fmt.Sprintf("写入 Milvus %d/%d 批", batchNo, batches))
		if err := r.store.Insert(ctx, docID, source, chunks[i:end], vecs); err != nil {
			return 0, err
		}
	}
	return len(chunks), nil
}

// Format 支持的文件格式（前端用于 accept 与提示）
type Format struct {
	Ext  string `json:"ext"`
	Type string `json:"type"`
}

// Formats 返回支持的文件格式列表
func (r *Rag) Formats() []Format {
	exts := loader.SupportedExts()
	out := make([]Format, 0, len(exts))
	for _, e := range exts {
		out = append(out, Format{Ext: e, Type: loader.Describe("a." + e)})
	}
	return out
}

// MaxUploadSize 单文件解析上限（字节）
func (r *Rag) MaxUploadSize() int64 { return loader.MaxFileSize }

// DescribeFile 返回文件名对应的类型描述
func (r *Rag) DescribeFile(name string) string { return loader.Describe(name) }

// ExtractText 只解析不上库（前端预览/编辑用）
func (r *Rag) ExtractText(name string, rd io.Reader) (string, error) {
	return loader.ExtractReader(name, rd)
}

// IngestFile 解析本地文件后入库（个人作用域）
func (r *Rag) IngestFile(ctx context.Context, path, mode string) (*IngestResult, error) {
	text, err := loader.ExtractFile(path)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(path)
	docID := strings.TrimSuffix(name, filepath.Ext(name))
	return r.IngestDocument(ctx, IngestInput{DocID: docID, Source: name, Mode: mode, Text: text})
}

// IngestReader 解析上传流后入库（HTTP 上传用）。
// scope 决定这批知识的可见范围（system / tenant / user，空值 = user）；
// spaceID 指定目标知识空间（可选，要求对空间有管理权）。
func (r *Rag) IngestReader(ctx context.Context, name, docID, source, mode, scope, spaceID string, rd io.Reader) (*IngestResult, string, error) {
	text, err := loader.ExtractReader(name, rd)
	if err != nil {
		return nil, "", err
	}
	if docID == "" {
		docID = strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	}
	if source == "" {
		source = filepath.Base(name)
	}
	res, err := r.IngestDocument(ctx, IngestInput{DocID: docID, Source: source, Mode: mode, Text: text, Scope: scope, SpaceID: spaceID})
	return res, text, err
}

// saveFailed 记录失败状态（便于前端与管理页面排查）。
// 失败文档也留在原目标空间：树里能看到失败行。
func (r *Rag) saveFailed(ctx context.Context, p *ingestParams) {
	_ = r.repo.Upsert(ctx, &Document{
		DocID: p.docID, UserID: p.owner, TenantID: p.tenant,
		Scope: p.scope, SpaceID: p.spaceID,
		Source: p.source, Mode: p.mode, Status: "failed",
		Chars: len([]rune(p.text)),
	})
}

// render 渲染提示词：优先取管理端当前生效版本，失败时回落到内置默认，
// 保证提示词服务（MySQL/Redis）异常时不阻断问答。
func (r *Rag) render(ctx context.Context, key string, vars map[string]string) string {
	if r.prompts != nil {
		s, err := r.prompts.Render(ctx, key, vars)
		if err == nil && strings.TrimSpace(s) != "" {
			return s
		}
		if err != nil {
			log.Warn("[rag] 渲染提示词失败，回落内置默认", "key", key, "err", err)
		}
	}
	if s, ok := prompt.RenderBuiltin(key, vars); ok {
		return s
	}
	return ""
}
