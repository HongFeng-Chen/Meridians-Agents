// 会话聊天编排：与 LLM 多轮对话，LLM 自主决定是否调用 Agent / MCP 工具。
//
// 流程（Chat）：
//  1. 追加 user 消息
//  2. 自动召回上下文（长期记忆 / RAG 知识库 / GraphRAG 图谱，全部 best-effort）
//  3. 组装工具目录（启用的 Agent 定义 + 启用的 MCP 工具）与最近对话记录，
//     LLM 循环输出 JSON：要么 {"final"} 直答，要么 {"action"} 调工具拿观察
//  4. 最终回复作为 assistant 消息落库，meta JSON 记录本轮链路
package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go_agent/internal/biz/agentfactory"
	"go_agent/internal/biz/history"
	"go_agent/internal/biz/llm"
	"go_agent/internal/biz/mcp"
	"go_agent/internal/biz/memory"
	"go_agent/internal/biz/rag"
	"go_agent/internal/biz/rag/graphrag"
	"go_agent/internal/pkg/identity"
)

const (
	chatMaxTurns      = 6    // LLM 决策循环最大轮数
	chatMaxHistory    = 20   // 注入提示词的最近消息条数
	chatHistoryClip   = 800  // 每条历史消息截断
	chatObservationCl = 3000 // 工具观察截断
	chatRagTopK       = 5    // RAG 召回条数
	chatMemTopK       = 5    // 记忆召回条数
	chatToolLimit     = 50   // 工具目录上限
	agentWaitTimeout  = 5 * time.Minute
	agentPollInterval = 2 * time.Second

	// —— 召回质量与延迟 ——
	recallTimeout   = 8 * time.Second // 单个召回源超时：慢源不拖垮整轮对话
	chatMemMinScore = 0.15            // 记忆绝对分数线（相似度 0~1）：低于此值视为噪声，
	//                                   注入只会稀释模型注意力、拉长 prompt（实测弱相关常在 0.03 量级）。
	chatRagMinRRF = rag.DefaultMinRRF // RAG 绝对分数线：RRF(K=60) 满分≈0.0328，
	//                        0.0145≈单通道前 9 名；低于线直接剔除，过滤实现在 biz/rag.FilterAbsScore。
)

// ChatDeps 聊天编排依赖（均为可选，nil 时跳过对应能力）
type ChatDeps struct {
	LLM    *llm.Manager          // 对话模型
	Rag    *rag.Rag              // RAG 检索 + 图谱召回
	Memory *memory.UseCase       // 长期记忆召回
	MCP    *mcp.UseCase          // MCP 工具目录与调用
	Agents *agentfactory.UseCase // Agent 目录与任务执行
}

// chatAction LLM 输出协议
type chatAction struct {
	Thought string `json:"thought"`
	Final   string `json:"final"`
	Action  struct {
		Type string         `json:"type"` // agent | mcp
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"action"`
}

// Chat 一轮完整对话：user 消息入库 → LLM 编排 → assistant 回复入库。
// atts 为本轮附件（先经 SaveMedia 上传；图片会以视觉方式交给 LLM，视频仅作文字说明）。
// 返回两条消息；LLM/工具失败时不返回 error，而是落一条失败的 assistant 消息（meta.ok=false）。
func (u *UseCase) Chat(ctx context.Context, id, content string, atts []Attachment) (*Message, *Message, error) {
	content = strings.TrimSpace(content)
	if content == "" && len(atts) == 0 {
		return nil, nil, fmt.Errorf("%w: 消息内容不能为空", ErrInvalidConv)
	}
	if utf8.RuneCountInString(content) > 20000 {
		return nil, nil, fmt.Errorf("%w: 消息过长（≤20000 字）", ErrInvalidConv)
	}
	conv, err := u.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}

	// 会话身份进 context：本轮对话内的记忆/RAG/GraphRAG 召回、MCP 调用
	// 落 op_histories 时自动带上 conv_id（会话链路时间线数据源）。
	ctx = history.WithConv(ctx, conv.ID)

	userMsg, err := u.AppendWithAttachments(ctx, conv.ID, RoleUser, content, "", 0, atts)
	if err != nil {
		return nil, nil, err
	}

	answer, meta := u.orchestrate(ctx, conv.ID, content, atts, conv.LLMSource)
	metaJSON := ""
	if len(meta) > 0 {
		b, _ := json.Marshal(meta)
		metaJSON = string(b)
	}
	assistantMsg, err := u.Append(ctx, conv.ID, RoleAssistant, answer, metaJSON, 0)
	if err != nil {
		return userMsg, nil, err
	}
	return userMsg, assistantMsg, nil
}

// orchestrate 上下文召回 + LLM 工具循环，返回最终回复与链路 meta。
// llmSource 为会话级默认数据源（空 = 跟随全局默认链路）：
// 仅作为本次调用的路由参数传入 LLM Manager，不修改任何全局数据源配置；
// Agent 任务仍按各自 Agent 定义的数据源执行。
func (u *UseCase) orchestrate(ctx context.Context, convID, content string, atts []Attachment, llmSource string) (string, map[string]any) {
	meta := map[string]any{"op": "chat"}
	if src := strings.TrimSpace(llmSource); src != "" {
		meta["llm_source"] = src
	}
	if n := attachmentMeta(atts); n != nil {
		meta["attachments"] = n
	}

	// 1. 自动召回上下文（best-effort）
	blocks, rmeta := u.recallContext(ctx, content)
	for k, v := range rmeta {
		meta[k] = v
	}
	if block := mediaBlock(atts); block != "" {
		blocks = append(blocks, block)
	}

	// 2. 工具目录 + 最近对话记录
	agents, mcps := u.toolCatalog(ctx)
	if len(agents)+len(mcps) == 0 {
		// 没有任何工具：单轮直答
		out, err := u.chatLLM(ctx, llmSource, u.chatSystem("", blocks), u.historyBlock(ctx, convID, content), atts)
		if err != nil {
			return u.failAnswer(err), map[string]any{"op": "chat", "ok": false, "error": err.Error()}
		}
		meta["turns"] = 1
		return strings.TrimSpace(out), meta
	}

	system := u.chatSystem(u.toolCatalogBlock(agents, mcps), blocks)
	transcript := u.historyBlock(ctx, convID, content)

	var observations []string
	var toolsUsed []string
	final := ""

	for turn := 1; turn <= chatMaxTurns; turn++ {
		userPayload := transcript
		for _, ob := range observations {
			userPayload += "\n## 工具观察\n" + ob
		}
		userPayload += "\n请根据以上信息输出严格 JSON：需要更多信息就调用工具，已足够则输出 final。"

		out, err := u.chatLLM(ctx, llmSource, system, userPayload, atts)
		if err != nil {
			return u.failAnswer(err), metaWithTurn(meta, toolsUsed, turn, true, err.Error())
		}
		act, perr := parseChatJSON(out)
		if perr != nil {
			observations = append(observations, fmt.Sprintf("[第 %d 轮] 输出不合规（%v），请严格输出 JSON 协议。", turn, perr))
			continue
		}
		if strings.TrimSpace(act.Final) != "" {
			final = strings.TrimSpace(act.Final)
			break
		}
		obs, toolLabel, oerr := u.execAction(ctx, convID, act)
		if toolLabel != "" {
			toolsUsed = append(toolsUsed, toolLabel)
		}
		if oerr != nil {
			obs = "[调用失败] " + oerr.Error()
		}
		observations = append(observations, fmt.Sprintf("[第 %d 轮] 调用 %s\n观察: %s", turn, toolLabel, clipRunes(obs, chatObservationCl)))
	}

	if final == "" {
		// 轮数耗尽：让模型基于全部观察收敛一次
		userPayload := transcript
		for _, ob := range observations {
			userPayload += "\n## 工具观察\n" + ob
		}
		userPayload += "\n已达最大轮数，请立即输出 final。"
		out, err := u.chatLLM(ctx, llmSource, system, userPayload, atts)
		if err != nil {
			return u.failAnswer(err), metaWithTurn(meta, toolsUsed, chatMaxTurns, true, err.Error())
		}
		if act, perr := parseChatJSON(out); perr == nil && strings.TrimSpace(act.Final) != "" {
			final = strings.TrimSpace(act.Final)
		} else {
			final = "（本轮未能生成有效回复，请重试）"
		}
	}
	return final, metaWithTurn(meta, toolsUsed, 0, false, "")
}

// recallContext 自动召回：长期记忆 + RAG 检索 + 图谱召回，全部 best-effort。
// 三路**并发**执行（此前为串行，最慢源决定总耗时），每路独立 8s 超时；
// 结果块按下标固定顺序拼接（记忆 → 知识库 → 图谱），保证 prompt 结构稳定。
func (u *UseCase) recallContext(ctx context.Context, content string) (blocks []string, meta map[string]any) {
	meta = map[string]any{}
	if u.deps == nil {
		return nil, meta
	}

	parts := make([]string, 3) // 0 记忆 / 1 知识库 / 2 图谱
	metas := make([]map[string]any, 3)
	var wg sync.WaitGroup
	run := func(i int, fn func(context.Context) (string, map[string]any)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, recallTimeout)
			defer cancel()
			parts[i], metas[i] = fn(c)
		}()
	}

	if u.deps.Memory != nil {
		run(0, func(c context.Context) (string, map[string]any) { return u.recallMemory(c, content) })
	}
	if u.deps.Rag != nil {
		run(1, func(c context.Context) (string, map[string]any) { return u.recallRag(c, content) })
		run(2, func(c context.Context) (string, map[string]any) { return u.recallGraph(c, content) })
	}
	wg.Wait()

	for i, p := range parts {
		if p == "" {
			continue
		}
		blocks = append(blocks, p)
		for k, v := range metas[i] {
			meta[k] = v
		}
	}
	return blocks, meta
}

// recallMemory 长期记忆（含记忆图谱）：绝对分数线过滤弱相关噪声
func (u *UseCase) recallMemory(ctx context.Context, content string) (string, map[string]any) {
	meta := map[string]any{}
	// 召回命名空间 = 当前请求用户（而不是写死的 "default"，否则所有用户的
	// 长期记忆会串在同一个命名空间里 —— 数据串号级事故）。
	res, err := u.deps.Memory.Recall(ctx, content, identity.UserID(ctx), chatMemTopK, true, memory.RecallSourceChat)
	if err != nil {
		meta["mem_error"] = err.Error()
		return "", meta
	}
	kept := filterMemories(res.Memories, chatMemMinScore)
	if filtered := len(res.Memories) - len(kept); filtered > 0 {
		meta["memories_filtered"] = filtered
	}
	if lines := memoryLinesOf(kept); len(lines) > 0 {
		meta["memories"] = len(lines)
		meta["memories_list"] = lines
	}
	if res.Graph != nil {
		meta["mem_graph_entities"] = len(res.Graph.Entities)
		meta["mem_graph_relations"] = len(res.Graph.Relations)
		meta["mem_graph_entities_list"] = entitySummaries(res.Graph.Entities)
		meta["mem_graph_relations_list"] = relationSummaries(res.Graph.Relations)
	}
	// 图谱块与记忆块合并输出（都归属「长期记忆」来源）
	var b strings.Builder
	if lines := memoryLinesOf(kept); len(lines) > 0 {
		b.WriteString("### 长期记忆\n" + strings.Join(lines, "\n"))
	}
	return b.String(), meta
}

// recallRag 知识库混合检索：RRF 相对分数线过滤长尾
func (u *UseCase) recallRag(ctx context.Context, content string) (string, map[string]any) {
	meta := map[string]any{}
	// 按当前用户隔离检索：只召回本人文档的分块（认证未启用时 = default 作用域）
	hits, err := u.deps.Rag.RetrieveForUser(ctx, content, identity.UserID(ctx))
	if err != nil {
		meta["rag_error"] = err.Error()
		return "", meta
	}
	kept := rag.FilterAbsScore(hits, chatRagMinRRF)
	if filtered := len(hits) - len(kept); filtered > 0 {
		meta["rag_filtered"] = filtered
	}
	if len(kept) > chatRagTopK {
		kept = kept[:chatRagTopK]
	}
	if len(kept) == 0 {
		return "", meta
	}
	lines := make([]string, 0, len(kept))
	for _, h := range kept {
		lines = append(lines, fmt.Sprintf("- [%.3f] %s（来源 %s）", h.Score, clipRunes(h.Text, 400), h.Source))
	}
	meta["rag_hits"] = len(kept)
	meta["rag_hits_list"] = ragHitSummaries(kept, chatRagTopK)
	return "### 知识库检索\n" + strings.Join(lines, "\n"), meta
}

// recallGraph 图谱召回（只检索不生成）
func (u *UseCase) recallGraph(ctx context.Context, content string) (string, map[string]any) {
	meta := map[string]any{}
	g, err := u.deps.Rag.GraphRecallForUser(ctx, content, identity.UserID(ctx))
	if err != nil {
		meta["graph_error"] = err.Error()
		return "", meta
	}
	lines := graphLines(g)
	if len(lines) == 0 {
		return "", meta
	}
	meta["graph_entities"] = len(g.Entities)
	meta["graph_relations"] = len(g.Relations)
	meta["graph_entities_list"] = entitySummaries(g.Entities)
	meta["graph_relations_list"] = relationSummaries(g.Relations)
	return "### 图谱上下文\n" + strings.Join(lines, "\n"), meta
}

// filterMemories 记忆过滤：相似度 < minScore 的视为噪声丢弃（保持原有降序）。
func filterMemories(mems []memory.RecalledMemory, minScore float64) []memory.RecalledMemory {
	out := make([]memory.RecalledMemory, 0, len(mems))
	for _, m := range mems {
		if float64(m.Score) >= minScore {
			out = append(out, m)
		}
	}
	return out
}

// filterHits 已迁移到 biz/rag.FilterAbsScore（会话与 RAG 问答共用同一绝对分数线）。

// —— 召回明细展开（会话链路时间线用，写入消息 meta）——

const recallDetailLimit = 20 // 明细列表条数上限

// ragHitSummaries RAG 命中明细：得分 / 来源 / 片段正文（截断）
func ragHitSummaries(hits []rag.Hit, k int) []map[string]any {
	out := make([]map[string]any, 0, min(len(hits), k))
	for i, h := range hits {
		if i >= k {
			break
		}
		out = append(out, map[string]any{
			"score":  h.Score,
			"source": h.Source,
			"doc_id": h.DocID,
			"text":   clipRunes(h.Text, 240),
		})
	}
	return out
}

// entitySummaries 图谱实体明细：名称 / 类型 / 描述（截断）
func entitySummaries(ents []graphrag.Entity) []map[string]any {
	out := make([]map[string]any, 0, min(len(ents), recallDetailLimit))
	for i, e := range ents {
		if i >= recallDetailLimit {
			break
		}
		out = append(out, map[string]any{
			"name": e.Name,
			"type": e.Type,
			"desc": clipRunes(e.Description, 160),
		})
	}
	return out
}

// relationSummaries 图谱关系明细：「头 -关系-> 尾」行
func relationSummaries(rels []graphrag.Relation) []string {
	out := make([]string, 0, min(len(rels), recallDetailLimit))
	for i, r := range rels {
		if i >= recallDetailLimit {
			break
		}
		out = append(out, fmt.Sprintf("%s —[%s]→ %s", r.Source, r.Relation, r.Target))
	}
	return out
}

// —— 提示词组装 ——

// —— 小工具 ——

// —— 附件与多模态 ——
