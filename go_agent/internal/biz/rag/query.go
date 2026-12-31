package rag

import (
	"context"
	"fmt"
	"go_agent/internal/biz/history"
	"go_agent/internal/biz/prompt"
	"go_agent/internal/pkg/trace"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/log"
)

// Query 完整 RAG 问答管线：
//
//	用户 Query
//	  ↓ ScopeCheck（LLM 判定是否属于知识库范围，out_scope 直接兜底）
//	  ↓ Rewrite（LLM 生成 1 条改写 query，失败降级用原问题）
//	  ↓ 并行召回：向量 topK + BM25 topK，RRF(K=60) 融合
//	  ↓ 过滤 RRF < minRRF（默认 0.0145，无保底）
//	  ↓ LLM 轻量预审（一次调用批量剔除可疑候选）
//	  ↓ Rerank 交叉打分写回 Score，过滤 < rerankMin（默认 0.45）
//	  ↓ 剩余候选作为上下文送入 LLM
//	  ↓ 候选为空 → 直接输出「知识库暂无相关资料」，不硬答
func (r *Rag) Query(ctx context.Context, question, filter string) (ans *Answer, err error) {
	// 外层 span 把「前置 / 检索 / 生成」几段括在一起：
	// 只看 rag.retrieve 无法回答「端到端慢在检索还是生成」。
	ctx, span := trace.Start(ctx, "rag.query",
		trace.String(trace.AttrKind, trace.KindRAG))
	defer func() { span.End(err) }()

	question = strings.TrimSpace(question)
	if question == "" {
		return nil, fmt.Errorf("问题为空")
	}
	key := AnswerCacheKey(question, filter)
	if cached, ok := r.cache.GetAnswer(ctx, key); ok {
		span.Set("rag.cached", true)
		cached.Cached = true
		return cached, nil
	}

	// —— 前置 1：范围判定 ——
	// 判定失败（LLM 异常/超时）按 in_scope 处理：宁可多检索一次，不误伤。
	if r.scopeCheck {
		if in, decided := r.checkScope(ctx, question); decided && !in {
			span.Set("rag.out_scope", true)
			ans = &Answer{Question: question, Answer: NoContextAnswer, NoContext: true}
			r.cache.PutAnswer(ctx, key, ans, r.cacheTTL)
			return ans, nil
		}
	}

	// —— 前置 2：查询改写 ——
	recallQuery := question
	if r.rewrite {
		if rw := r.rewriteQuery(ctx, question); rw != "" && rw != question {
			span.Set("rag.rewrite", rw)
			recallQuery = rw
		}
	}

	// —— 召回（元数据过滤表达式在 HybridSearch 内下推到 Milvus）——
	hits, err := r.recall(ctx, recallQuery, filter)
	if err != nil {
		return nil, err
	}
	span.Set(trace.AttrRAGHits, len(hits))

	// —— RRF 绝对分数线：低于线的候选剔除（无保底，滤空即空）——
	kept := FilterAbsScore(hits, r.minRRF)
	filteredOut := len(hits) - len(kept)
	if filteredOut > 0 {
		span.Set("rag.rrf_filtered_out", filteredOut)
	}
	hits = kept

	// —— LLM 轻量预审：批量剔除可疑候选 ——
	if r.prescreen && len(hits) > 0 {
		kept, dropped := r.prescreenHits(ctx, question, hits)
		if dropped > 0 {
			span.Set("rag.prescreen_dropped", dropped)
			filteredOut += dropped
		}
		hits = kept
	}

	// —— Rerank 交叉打分 + 相关性下限 ——
	// rerank 成功时 Score 已被写回为 0~1 语义相关性分，可按绝对阈值过滤；
	// 未启用/失败时保持 RRF 原序与原分，不做 0.45 过滤（刻度不同）。
	hits, reranked := r.rerankHits(ctx, recallQuery, hits)
	if reranked && len(hits) > 0 {
		kept := FilterAbsScore(hits, r.rerankMin)
		if dropped := len(hits) - len(kept); dropped > 0 {
			span.Set("rag.rerank_filtered_out", dropped)
			filteredOut += dropped
		}
		hits = kept
	}
	if len(hits) > r.topN {
		hits = hits[:r.topN]
	}

	// —— 空候选兜底：不硬答 ——
	if len(hits) == 0 {
		span.Set("rag.no_context", true)
		ans = &Answer{Question: question, Answer: NoContextAnswer, FilteredOut: filteredOut, NoContext: true}
		r.cache.PutAnswer(ctx, key, ans, r.cacheTTL)
		return ans, nil
	}

	var sb strings.Builder
	for i, h := range hits {
		fmt.Fprintf(&sb, "[%d] (来源: %s)\n%s\n\n", i+1, h.Source, h.Text)
	}
	// 提示词由管理端维护（/api/prompts），改词即时生效，无需重启
	systemPrompt := r.render(ctx, prompt.KeyRAGSystem, nil)
	userPrompt := r.render(ctx, prompt.KeyRAGUser, map[string]string{
		"context":  sb.String(),
		"question": question,
	})

	answer, err := r.llm.Chat(ctx, systemPrompt, userPrompt)
	if err != nil {
		return nil, fmt.Errorf("生成回答: %w", err)
	}
	ans = &Answer{Question: question, Answer: answer, Citations: hits, FilteredOut: filteredOut}
	r.cache.PutAnswer(ctx, key, ans, r.cacheTTL)
	return ans, nil
}

// checkScope 范围判定：LLM 判断问题是否属于知识库检索范围。
// 返回 (是否在范围内, 是否得出结论)；LLM 失败时 decided=false，由调用方降级放行。
func (r *Rag) checkScope(ctx context.Context, question string) (inScope bool, decided bool) {
	sys := r.render(ctx, prompt.KeyRAGScope, nil)
	if sys == "" {
		return true, false
	}
	out, err := r.llm.ChatTemp(ctx, sys, question, 0)
	if err != nil {
		log.Warn("[rag] 范围判定失败，降级放行", "err", err)
		return true, false
	}
	out = strings.ToLower(strings.TrimSpace(out))
	decided = true
	inScope = !strings.Contains(out, "out_scope") && !strings.Contains(out, "outscope")
	return inScope, decided
}

// rewriteQuery 查询改写：生成 1 条更适合检索的 query。失败返回空串（用原问题）。
func (r *Rag) rewriteQuery(ctx context.Context, question string) string {
	sys := r.render(ctx, prompt.KeyRAGRewrite, nil)
	if sys == "" {
		return ""
	}
	out, err := r.llm.ChatTemp(ctx, sys, question, 0.2)
	if err != nil {
		log.Warn("[rag] 查询改写失败，用原问题", "err", err)
		return ""
	}
	out = strings.TrimSpace(out)
	// 改写结果兜底约束：太长/为空/与原问题相同都退回原问题
	if out == "" || len([]rune(out)) > 120 || out == question {
		return ""
	}
	return out
}

// prescreenHits LLM 轻量预审：一次调用批量判断候选是否可疑。
// 返回 (保留的命中, 剔除数)；LLM 失败或解析异常时原样保留（fail-open）。
func (r *Rag) prescreenHits(ctx context.Context, question string, hits []Hit) ([]Hit, int) {
	sys := r.render(ctx, prompt.KeyRAGPrescreen, nil)
	if sys == "" || r.llm == nil {
		return hits, 0
	}
	var sb strings.Builder
	const preview = 240 // 每条候选只带前 240 字，控制预审 token 成本
	for i, h := range hits {
		text := h.Text
		if len([]rune(text)) > preview {
			text = string([]rune(text)[:preview]) + "…"
		}
		fmt.Fprintf(&sb, "%d. %s\n", i+1, strings.ReplaceAll(text, "\n", " "))
	}
	user := fmt.Sprintf("问题：%s\n\n候选片段：\n%s", question, sb.String())
	out, err := r.llm.ChatTemp(ctx, sys, user, 0)
	if err != nil {
		log.Warn("[rag] 预审失败，全部保留", "err", err)
		return hits, 0
	}
	// 解析：期望每行「<编号> keep|drop」；解析不了的条目默认保留
	drops := map[int]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(strings.ToLower(line))
		if !strings.Contains(line, "drop") {
			continue
		}
		if n := leadingInt(line); n >= 1 && n <= len(hits) {
			drops[n-1] = true
		}
	}
	if len(drops) == 0 || len(drops) == len(hits) {
		// 全保留 / 全剔除（可疑：模型误判整批）都原样返回，交给 rerank 阈值兜底
		return hits, 0
	}
	kept := make([]Hit, 0, len(hits)-len(drops))
	for i, h := range hits {
		if !drops[i] {
			kept = append(kept, h)
		}
	}
	return kept, len(drops)
}

// leadingInt 提取字符串开头（跳过非数字前缀）的第一个整数；无数字返回 0。
func leadingInt(s string) int {
	start := -1
	for i, c := range s {
		if c >= '0' && c <= '9' {
			start = i
			break
		}
	}
	if start < 0 {
		return 0
	}
	n := 0
	for _, c := range s[start:] {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
		if n > 1_000_000 {
			break
		}
	}
	return n
}

// DefaultMinRRF RRF 绝对分数线默认值（K=60）：满分 2/(60+1)≈0.0328（双通道双第一），
// 0.0145 ≈ 「至少在单通道排进前 9 名，或同时出现在双通道」。
const DefaultMinRRF = 0.0145

// DefaultRerankMin 交叉编码器相关性下限默认值（0~1 语义相关性分数，与 RRF 排名分不同刻度）。
const DefaultRerankMin = 0.45

// NoContextAnswer 候选全被过滤时的兜底话术：宁可不答，不让模型拿低相关文本硬编。
const NoContextAnswer = "知识库暂无相关资料"

// FilterAbsScore RRF 绝对分数线过滤：剔除 Score < min 的命中，无保底。
// 候选全被滤空是有效信号（本次召回整体不相关），由问答管线兜底输出 NoContextAnswer。
// min ≤ 0 表示不过滤（原样返回）。
func FilterAbsScore(hits []Hit, min float64) []Hit {
	if len(hits) == 0 || min <= 0 {
		return hits
	}
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if h.Score >= float32(min) {
			out = append(out, h)
		}
	}
	return out
}

// Retrieve 混合检索（Dense + BM25，RRF 融合）。
// 每次召回异步落一条 RAG 召回历史（op_histories），任务内调用自动关联 task。
func (r *Rag) Retrieve(ctx context.Context, question, filter string) (hits []Hit, err error) {
	start := time.Now()
	// 检索 span：embedding + 向量检索 + rerank 三段都在里面，
	// 与 rag.query 的差值是「生成」的耗时。
	ctx, span := trace.Start(ctx, "rag.retrieve",
		trace.String(trace.AttrKind, trace.KindRAG))
	defer func() {
		span.Set(trace.AttrRAGHits, len(hits))
		span.End(err)
	}()
	defer func() {
		if r.hist == nil {
			return
		}
		rec := &history.Record{
			Kind:      history.KindRagRecall,
			Ref:       filter,
			Query:     question,
			OK:        err == nil,
			LatencyMS: time.Since(start).Milliseconds(),
		}
		if err != nil {
			rec.Summary = err.Error()
		} else {
			summary := fmt.Sprintf("召回 %d 条", len(hits))
			for i, h := range hits {
				if i >= 3 {
					break
				}
				summary += fmt.Sprintf("；%s(%.3f)", h.DocID, h.Score)
			}
			rec.Summary = summary
			rec.Detail = buildRecallDetail(filter, hits)
		}
		r.hist.Record(ctx, rec)
	}()

	qvec, err := r.embed.EmbedOne(ctx, question)
	if err != nil {
		return nil, fmt.Errorf("embed question: %w", err)
	}
	hits, err = r.store.HybridSearch(ctx, question, qvec, r.topK, filter)
	if err != nil {
		return nil, err
	}
	hits, reranked := r.rerankHits(ctx, question, hits)
	if reranked && len(hits) > 0 {
		// rerank 成功：Score 已是 0~1 相关性分，按绝对下限过滤
		hits = FilterAbsScore(hits, r.rerankMin)
	}
	return hits, nil
}

// chunkDocIDField Milvus 分块集合里的文档 ID 字段名（与 milvusdb/models 保持一致）。
// 放在 biz 层是为了让「按用户白名单过滤」的表达式构造不依赖存储实现。
const chunkDocIDField = "doc_id"

// recall 纯召回（不含 rerank）：embed 问题 → Dense + BM25 混合检索。
// 问答管线的第一段；外部直接调用的 Retrieve 在其上叠加精排。
func (r *Rag) recall(ctx context.Context, question, filter string) ([]Hit, error) {
	qvec, err := r.embed.EmbedOne(ctx, question)
	if err != nil {
		return nil, fmt.Errorf("embed question: %w", err)
	}
	return r.store.HybridSearch(ctx, question, qvec, r.topK, filter)
}

// rerankHits 召回精排：交叉编码器重排，并把 0~1 语义相关性分写回 Hit.Score。
// 成功时返回 (重排后的命中, true)；任何失败静默降级为检索原序（精排是增强，不是依赖）。
// 注意：成功后 Score 的刻度从 RRF 排名分变为相关性分，调用方据此选择过滤阈值。
func (r *Rag) rerankHits(ctx context.Context, question string, hits []Hit) ([]Hit, bool) {
	if r.rerank == nil || len(hits) <= 1 {
		return hits, false
	}
	rerankCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	docs := make([]string, len(hits))
	for i, h := range hits {
		docs[i] = h.Text
	}
	order, scores, err := r.rerank.Rerank(rerankCtx, question, docs)
	if err != nil || len(order) == 0 {
		return hits, false
	}
	out := make([]Hit, 0, len(order))
	for _, idx := range order {
		if idx >= 0 && idx < len(hits) {
			h := hits[idx]
			if idx < len(scores) && scores[idx] > 0 {
				h.Score = float32(scores[idx]) // 写回相关性分，替换 RRF 排名分
			}
			out = append(out, h)
		}
	}
	return out, true
}

// evidenceAdapter 把 ChunkStore 的过滤查询适配为 graphrag.Evidence
type evidenceAdapter struct {
	store ChunkStore
}

func (e *evidenceAdapter) Texts(ctx context.Context, docID string, idxs []int64) ([]string, error) {
	if len(idxs) == 0 {
		return nil, nil
	}
	list := make([]string, len(idxs))
	for i, v := range idxs {
		list[i] = fmt.Sprintf("%d", v)
	}
	filter := fmt.Sprintf(`doc_id == %s and chunk_idx in [%s]`, quote(docID), strings.Join(list, ","))
	hits, err := e.store.GetTexts(ctx, filter, 10)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Text)
	}
	return out, nil
}

// quote 转义 Milvus 标量过滤表达式中的字符串字面量
func quote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
