package service

// RAG / GraphRAG 管理面。
//
// 本文件是 api/rag/v1/rag.proto 的服务端实现：方法签名由 protoc 生成，
// 通过 v1.RegisterRagServiceHTTPServer / RegisterRagServiceGRPCServer 注册，
// 一份实现同时对外提供 REST 与 gRPC 两种调用方式。
//
// 分层约定：这里只做「协议 ↔ 领域模型」的转换与参数校验，解析、分块、
// 检索、图谱抽取等业务全部在 internal/biz/rag。

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"time"

	v1 "go_agent/api/rag/v1"
	"go_agent/internal/biz/rag"
	"go_agent/internal/conf"
	"go_agent/internal/pkg/httpx"
)

// RagService RAG 管理面：导入、检索问答、图谱、文档管理、文件解析。
type RagService struct {
	v1.UnimplementedRagServiceServer

	uc  *rag.Rag
	cfg *conf.Data
}

// 编译期断言：同一份实现必须同时满足 HTTP 与 gRPC 两套生成接口。
var (
	_ v1.RagServiceHTTPServer = (*RagService)(nil)
	_ v1.RagServiceServer     = (*RagService)(nil)
)

// NewRagService 创建 RAG 服务
func NewRagService(uc *rag.Rag, c *conf.Data) *RagService {
	return &RagService{uc: uc, cfg: c}
}

// Health 服务健康检查与运行参数。
func (s *RagService) Health(_ context.Context, _ *v1.HealthRequest) (*v1.HealthReply, error) {
	return &v1.HealthReply{
		Status: "ok",
		Time:   time.Now().Format(time.RFC3339),
		Rag:    toRagInfo(s.uc.Info()),
	}, nil
}

// Ingest 文本入库：分块 -> 向量化 -> Milvus -> MySQL 元数据 -> 清缓存。
func (s *RagService) Ingest(ctx context.Context, req *v1.IngestRequest) (*v1.IngestResult, error) {
	res, err := s.ingest(ctx, req, req.GetMode())
	if err != nil {
		return nil, err
	}
	return res, nil
}

// GraphIngest 图谱构建：LLM 抽取实体与关系后入图集合（mode 固定 graph）。
func (s *RagService) GraphIngest(ctx context.Context, req *v1.IngestRequest) (*v1.IngestResult, error) {
	return s.ingest(ctx, req, "graph")
}

func (s *RagService) ingest(ctx context.Context, req *v1.IngestRequest, mode string) (*v1.IngestResult, error) {
	if strings.TrimSpace(req.GetText()) == "" {
		return nil, badRequest("请求体无效，需要 text 字段")
	}
	res, err := s.uc.IngestDocument(ctx, rag.IngestInput{
		DocID:   req.GetDocId(),
		Source:  req.GetSource(),
		Mode:    mode,
		Text:    req.GetText(),
		Scope:   req.GetScope(),
		SpaceID: req.GetSpaceId(),
	})
	if err != nil {
		return nil, ragErr(err)
	}
	return toIngestResult(res), nil
}

// Query 混合检索问答（Dense + BM25，RRF 融合）。
func (s *RagService) Query(ctx context.Context, req *v1.QueryRequest) (*v1.Answer, error) {
	if strings.TrimSpace(req.GetQuestion()) == "" {
		return nil, badRequest("请求体无效，需要 question 字段")
	}
	// 隔离：过滤条件一律由服务端按当前登录用户生成，忽略客户端传入的 filter，
	// 否则客户端可用任意表达式检索他人文档（也是表达式注入面）。
	filter, empty, err := s.uc.DocFilterForUser(ctx, scopeUser(ctx))
	if err != nil {
		return nil, internalErr(err)
	}
	if empty {
		return &v1.Answer{Question: req.GetQuestion(), Answer: "你当前没有已入库的文档，无法回答。", Citations: []*v1.Hit{}}, nil
	}
	ans, err := s.uc.Query(ctx, req.GetQuestion(), filter)
	if err != nil {
		return nil, internalErr(err)
	}
	out := &v1.Answer{Question: ans.Question, Answer: ans.Answer, Cached: ans.Cached, FilteredOut: int32(ans.FilteredOut), NoContext: ans.NoContext}
	out.Citations = make([]*v1.Hit, 0, len(ans.Citations))
	for _, h := range ans.Citations {
		out.Citations = append(out.Citations, toHit(h))
	}
	return out, nil
}

// GraphQuery 图谱问答：实体召回 + 多跳扩展 + 原文证据。
func (s *RagService) GraphQuery(ctx context.Context, req *v1.GraphQueryRequest) (*v1.GraphAnswer, error) {
	if strings.TrimSpace(req.GetQuestion()) == "" {
		return nil, badRequest("请求体无效，需要 question 字段")
	}
	ans, err := s.uc.GraphQueryForUser(ctx, req.GetQuestion(), scopeUser(ctx))
	if err != nil {
		return nil, internalErr(err)
	}
	return toGraphAnswer(ans), nil
}

// GetStats 系统概览。
func (s *RagService) GetStats(ctx context.Context, _ *v1.GetStatsRequest) (*v1.StatsReply, error) {
	st := s.uc.Stats(ctx)
	return &v1.StatsReply{
		MilvusUri:  s.cfg.GetMilvus().GetUri(),
		Collection: s.cfg.GetMilvus().GetCollection(),
		Chunks:     int32(st.Chunks),
		Docs:       int32(st.Docs),
		Entities:   int32(st.Entities),
		Relations:  int32(st.Relations),
		Rag:        toRagInfo(s.uc.Info()),
		Stores: map[string]string{
			"vector": "milvus",
			"meta":   "mysql/rag_documents",
			"cache":  "redis/rag:ans:*",
		},
	}, nil
}

// ListDocs 文档列表。space_id 非空时按空间过滤（知识空间树按节点查看）。
func (s *RagService) ListDocs(ctx context.Context, req *v1.ListDocsRequest) (*v1.ListDocsReply, error) {
	var (
		list []rag.Document
		err  error
	)
	if sid := strings.TrimSpace(req.GetSpaceId()); sid != "" {
		list, err = s.uc.ListDocsInSpace(ctx, sid, int(req.GetLimit()))
	} else {
		list, err = s.uc.ListDocs(ctx, req.GetScope(), int(req.GetLimit()))
	}
	if err != nil {
		return nil, internalErr(err)
	}
	out := &v1.ListDocsReply{Docs: make([]*v1.Document, 0, len(list)), Total: int32(len(list))}
	for _, d := range list {
		out.Docs = append(out.Docs, &v1.Document{
			DocId:     d.DocID,
			Source:    d.Source,
			Mode:      d.Mode,
			Status:    d.Status,
			Chars:     int32(d.Chars),
			Chunks:    int32(d.Chunks),
			Entities:  int32(d.Entities),
			Relations: int32(d.Relations),
			Checksum:  d.Checksum,
			Scope:     d.Scope,
			UserId:    d.UserID,
			TenantId:  d.TenantID,
			SpaceId:   d.SpaceID,
			CreatedAt: d.CreatedAt.Format(time.RFC3339),
			UpdatedAt: d.UpdatedAt.Format(time.RFC3339),
		})
	}
	return out, nil
}

// DeleteDoc 删除文档（向量分块 + 图谱孤儿节点 + 元数据 + 缓存）。
func (s *RagService) DeleteDoc(ctx context.Context, req *v1.DeleteDocRequest) (*v1.DeleteDocReply, error) {
	if strings.TrimSpace(req.GetDocId()) == "" {
		return nil, badRequest("doc_id 不能为空")
	}
	doc, err := s.uc.GetDoc(ctx, req.GetDocId())
	if err != nil {
		return nil, internalErr(err)
	}
	if doc == nil {
		return nil, notFound("文档不存在：" + req.GetDocId())
	}
	// 删除权限按文档自身作用域判定：系统知识要平台管理员，租户共享要租户管理员
	// 或贡献者，个人知识仅本人。规则在 biz 层（rag.CanWriteDoc），这里只负责翻译成 403。
	if !rag.CanWriteDoc(ctx, doc) {
		return nil, forbidden("RAG_SCOPE_FORBIDDEN",
			"无权删除该文档（作用域与当前身份的可见范围不一致）")
	}
	res, err := s.uc.DeleteDoc(ctx, req.GetDocId())
	if err != nil {
		return nil, ragErr(err)
	}
	return &v1.DeleteDocReply{
		DocId:            req.GetDocId(),
		DeletedChunks:    int32(anyInt(res["deleted_chunks"])),
		DeletedEntities:  int32(anyInt(res["deleted_entities"])),
		DeletedRelations: int32(anyInt(res["deleted_relations"])),
		GraphWarning:     anyString(res["graph_warning"]),
	}, nil
}

// MoveDoc 把文档移动到目标知识空间（知识空间树整理用）。
// 权限双闸在 biz 层：文档可写 + 目标空间可管理。
func (s *RagService) MoveDoc(ctx context.Context, docID, spaceID string) (*rag.Document, error) {
	return s.uc.MoveDoc(ctx, docID, spaceID)
}

// SyncDocIndex 补建文档缺失的索引（仅向量 → 补图谱 / 仅图谱 → 补向量），补齐后升级双索引。
func (s *RagService) SyncDocIndex(ctx context.Context, docID string) (*rag.IngestResult, error) {
	return s.uc.SyncDocIndex(ctx, docID)
}

// ListFormats 支持的文件格式清单。
func (s *RagService) ListFormats(_ context.Context, _ *v1.ListFormatsRequest) (*v1.ListFormatsReply, error) {
	formats := s.uc.Formats()
	out := &v1.ListFormatsReply{Formats: make([]*v1.Format, 0, len(formats)), MaxSize: s.uc.MaxUploadSize()}
	for _, f := range formats {
		out.Formats = append(out.Formats, &v1.Format{Ext: f.Ext, Type: f.Type})
	}
	return out, nil
}

// ExtractText 解析文件为纯文本，不入库。
//
// HTTP 走 multipart（文件名与内容来自解码器），gRPC 直接填 file/name。
func (s *RagService) ExtractText(ctx context.Context, req *v1.ExtractTextRequest) (*v1.ExtractTextReply, error) {
	file, err := httpx.ResolveFile(ctx, req.GetFile(), req.GetName())
	if err != nil {
		return nil, err
	}
	text, err := s.uc.ExtractText(file.Filename, bytes.NewReader(file.Data))
	if err != nil {
		return nil, badRequest(err.Error())
	}
	return &v1.ExtractTextReply{
		Name:  file.Filename,
		Type:  s.uc.DescribeFile(file.Filename),
		Chars: int32(len([]rune(text))),
		Text:  text,
	}, nil
}

// UploadAndIngest 上传文件并直接入库。
func (s *RagService) UploadAndIngest(ctx context.Context, req *v1.UploadAndIngestRequest) (*v1.UploadAndIngestReply, error) {
	file, err := httpx.ResolveFile(ctx, req.GetFile(), req.GetName())
	if err != nil {
		return nil, err
	}
	mode := req.GetMode()
	if mode == "" {
		mode = "rag"
	}
	res, _, err := s.uc.IngestReader(ctx, file.Filename, req.GetDocId(), req.GetSource(), mode, req.GetScope(), req.GetSpaceId(), bytes.NewReader(file.Data))
	if err != nil {
		return nil, ragErr(err)
	}
	out := &v1.UploadAndIngestReply{
		DocId:   res.DocID,
		Source:  res.Source,
		Name:    filepath.Base(file.Filename),
		Chars:   int32(res.Chars),
		Mode:    res.Mode,
		Deduped: res.Deduped,
		Purged:  int32(res.Purged),
	}
	// 双索引会同时返回两套计数：调用方按需展示，不用再猜 mode 是哪一种
	out.Chunks = int32(res.Chunks)
	out.Entities = int32(res.Entities)
	out.Relations = int32(res.Relations)
	return out, nil
}

// DocContent 文档原文分块（知识空间文档详情弹层）。
func (s *RagService) DocContent(ctx context.Context, req *v1.DocContentRequest) (*v1.DocContentReply, error) {
	docID := strings.TrimSpace(req.GetDocId())
	if docID == "" {
		return nil, badRequest("请求体无效，需要 doc_id 字段")
	}
	doc, items, err := s.uc.DocContent(ctx, docID, int(req.GetLimit()))
	if err != nil {
		return nil, ragErr(err)
	}
	out := &v1.DocContentReply{
		DocId:  doc.DocID,
		Source: doc.Source,
		Mode:   doc.Mode,
		Status: doc.Status,
		Chunks: int32(len(items)),
		Items:  make([]*v1.Hit, 0, len(items)),
	}
	for _, h := range items {
		out.Items = append(out.Items, &v1.Hit{
			Id:       h.ID,
			DocId:    h.DocID,
			ChunkIdx: int32(h.ChunkIdx),
			Source:   h.Source,
			Text:     h.Text,
		})
	}
	// 图谱侧：仅图谱 / 双索引文档附带实体与关系（文档详情弹层「图谱」Tag）
	if doc.Mode == "graph" || doc.Mode == "both" {
		s.fillDocGraph(ctx, docID, out)
	}
	return out, nil
}

// fillDocGraph 读取文档的图谱实体与关系填入详情。
// 图谱读取失败不阻塞分块展示：留空，前端按「图谱读取失败」提示。
func (s *RagService) fillDocGraph(ctx context.Context, docID string, out *v1.DocContentReply) {
	ents, rels, err := s.uc.DocGraph(ctx, docID, 200)
	if err != nil {
		return
	}
	out.GraphEntities = make([]*v1.GraphEntity, 0, len(ents))
	for _, e := range ents {
		out.GraphEntities = append(out.GraphEntities, &v1.GraphEntity{
			Name:        e.Name,
			Type:        e.Type,
			Description: e.Description,
			Freq:        int32(e.Freq),
		})
	}
	out.GraphRelations = make([]*v1.GraphRelation, 0, len(rels))
	for _, r := range rels {
		out.GraphRelations = append(out.GraphRelations, &v1.GraphRelation{
			Source:      r.Source,
			Target:      r.Target,
			Relation:    r.Relation,
			Description: r.Description,
			Weight:      r.Weight,
		})
	}
}

// IngestUrl 在线 URL 导入：服务端拉取网页正文并入库。
func (s *RagService) IngestUrl(ctx context.Context, req *v1.IngestUrlRequest) (*v1.IngestResult, error) {
	if strings.TrimSpace(req.GetUrl()) == "" {
		return nil, badRequest("请求体无效，需要 url 字段")
	}
	mode := req.GetMode()
	if mode == "" {
		mode = "rag"
	}
	res, err := s.uc.IngestUrl(ctx, rag.IngestUrlInput{
		URL:     req.GetUrl(),
		DocID:   req.GetDocId(),
		Source:  req.GetSource(),
		Mode:    mode,
		SpaceID: req.GetSpaceId(),
	})
	if err != nil {
		return nil, ragErr(err)
	}
	return toIngestResult(res), nil
}

// IngestWithProgress 文本入库（V2）：把 progress_id 绑进 ctx 上报阶段进度，
// 请求结束（成功或失败）统一收尾进度。错误口径与 Ingest 一致。
func (s *RagService) IngestWithProgress(ctx context.Context, req *v1.IngestWithProgressRequest) (*v1.IngestResult, error) {
	pc := rag.WithIngestProgress(ctx, req.GetProgressId())
	res, err := s.Ingest(pc, &v1.IngestRequest{
		DocId:   req.GetDocId(),
		Source:  req.GetSource(),
		Text:    req.GetText(),
		Mode:    req.GetMode(),
		Scope:   req.GetScope(),
		SpaceId: req.GetSpaceId(),
	})
	rag.FinishIngestProgress(pc, errText(err))
	return res, err
}

// IngestUrlWithProgress 在线 URL 导入（V2）：多带 progress_id 上报进度。
func (s *RagService) IngestUrlWithProgress(ctx context.Context, req *v1.IngestUrlWithProgressRequest) (*v1.IngestResult, error) {
	pc := rag.WithIngestProgress(ctx, req.GetProgressId())
	res, err := s.IngestUrl(pc, &v1.IngestUrlRequest{
		Url:     req.GetUrl(),
		DocId:   req.GetDocId(),
		Source:  req.GetSource(),
		Mode:    req.GetMode(),
		SpaceId: req.GetSpaceId(),
	})
	rag.FinishIngestProgress(pc, errText(err))
	return res, err
}

// GetIngestProgress 查询入库进度；进度不存在时返回 found=false。
func (s *RagService) GetIngestProgress(_ context.Context, req *v1.GetIngestProgressRequest) (*v1.IngestProgressReply, error) {
	st, ok := rag.IngestProgressStore.Get(req.GetId())
	if !ok {
		return &v1.IngestProgressReply{Found: false}, nil
	}
	return &v1.IngestProgressReply{
		Found: true,
		Progress: &v1.IngestProgress{
			Step:      st.Step,
			Detail:    st.Detail,
			Done:      st.Done,
			Error:     st.Error,
			UpdatedAt: st.UpdatedAt,
		},
	}, nil
}
