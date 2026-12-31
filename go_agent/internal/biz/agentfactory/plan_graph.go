package agentfactory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// stepSeed 单个步骤的输入：总任务 + 已完成步骤 + 当前步骤
func (u *UseCase) stepSeed(input string, done []string, goal string) string {
	var b strings.Builder
	b.WriteString("## 总任务\n")
	b.WriteString(input)
	b.WriteString("\n\n")
	if len(done) > 0 {
		b.WriteString("## 已完成步骤\n")
		for _, d := range done {
			b.WriteString("- ")
			b.WriteString(truncateRunes(d, 800))
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("## 当前步骤\n")
	b.WriteString(goal)
	b.WriteString("\n\n只完成当前这一步，不要越界做后续步骤。信息足够就直接给出 final。\n\n## 执行记录\n")
	return b.String()
}

func (u *UseCase) plannerPrompt(def *AgentDef, extra string) string {
	var b strings.Builder
	b.WriteString("你是 Agent「")
	b.WriteString(def.Name)
	b.WriteString("」的规划器，负责把任务拆成清晰、可执行的步骤。\n")
	if def.Description != "" {
		b.WriteString("Agent 职责：")
		b.WriteString(def.Description)
		b.WriteString("\n")
	}
	members := u.memberKeys(def)
	if len(members) > 0 {
		b.WriteString("\n可用执行成员（需要跨专长协作时把 agent 填成成员标识，否则留空由本 Agent 自己执行）：\n")
		for _, m := range members {
			b.WriteString("- ")
			b.WriteString(m)
			b.WriteString("\n")
		}
	}
	if extra != "" {
		b.WriteString("\n## 额外要求\n")
		b.WriteString(extra)
		b.WriteString("\n")
	}
	b.WriteString(`
只输出一个 JSON 对象，不要输出其他文字：
{"steps":[{"goal":"这一步要达成的具体目标","agent":"成员标识或空字符串","depends_on":[1]}]}

要求：
1. 步骤数控制在 1~6 个，按依赖顺序排列
2. depends_on 填依赖的步骤序号（从 1 开始的数组）；省略或空数组 = 依赖紧邻的上一步（按顺序串行执行）；
   多个步骤之间没有依赖时，明确写出各自只依赖哪些步骤，它们会被并行执行以加速
3. 每步写清产出物，不要写"分析一下"这类空泛步骤
4. 步骤之间不重复，后一步可直接使用前面步骤的结果
5. 能一步做完就不要拆成两步`)
	return b.String()
}

// makePlan 生成步骤计划
func (u *UseCase) makePlan(ctx context.Context, def *AgentDef, input, extra string, rec *Recorder) ([]planStep, error) {
	rec.turn++
	// 规划输出是 JSON（{"steps":[...]}）：低温 + JSON 模式，稳定且省自纠轮
	out, err := u.chatWithOpts(ctx, def, u.plannerPrompt(def, extra), "## 任务\n"+input, 0.2, true)
	if err != nil {
		return nil, err
	}
	var p struct {
		Steps []planStep `json:"steps"`
	}
	if err := decodeJSONInto(out, &p); err != nil {
		return nil, err
	}
	steps := make([]planStep, 0, len(p.Steps))
	for _, s := range p.Steps {
		s.Goal = strings.TrimSpace(s.Goal)
		s.Agent = strings.TrimSpace(s.Agent)
		if s.Goal == "" {
			continue
		}
		steps = append(steps, s)
		if len(steps) >= 6 {
			break
		}
	}
	return steps, nil
}

// synthesizePlan 把步骤产出整合成最终答案
func (u *UseCase) synthesizePlan(ctx context.Context, def *AgentDef, input string, done []string) (string, error) {
	system := "你是 Agent「" + def.Name + "」，负责把各步骤产出整合成一份面向用户的最终答案。"
	if def.System != "" {
		system += "\n\n## 角色设定\n" + def.System
	}
	system += `

要求：
1. 直接输出最终答案本身，不要罗列步骤过程，不要输出 JSON
2. 失败或缺失的步骤要如实说明，不要编造
3. 结论优先，过程只在必要时简述`
	user := "## 总任务\n" + input + "\n\n## 步骤产出\n" + strings.Join(done, "\n\n")
	return u.chatWith(ctx, def, system, user)
}

// execPlanStep 执行一个计划步骤：指定成员则委派，否则用自身工具循环。
// 派生 Recorder 并置 silentFinal（单步产出不是任务最终答案），
// 并发波次下每个步骤有独立轮次计数，不会互相踩。
// loopSt 为该步骤的工具循环状态（见 cloneForStep；传 nil 则全新）。
func (u *UseCase) execPlanStep(ctx context.Context, def *AgentDef, rec *Recorder, system, input string, done []string, st planStep, loopSt *RunState) (string, error) {
	stepRec := rec.derive()
	stepRec.silentFinal = true
	if st.Agent != "" && st.Agent != def.AgentKey {
		return u.delegate(ctx, stepRec, st.Agent, u.stepSeed(input, done, st.Goal))
	}
	res, err := u.runToolLoop(ctx, def, system, u.stepSeed(input, done, st.Goal), clampInt(u.turnBudget(def, 4), 2, 8), stepRec, loopSt)
	if err != nil {
		return "", err
	}
	return res.Answer, nil
}

// runPlanExecute 规划-执行分离：先一次性出完整计划，再按依赖分波执行（O4），
// 每个波次边界落 checkpoint（O2，崩溃/审批后续跑），单步失败触发重规划（上限 2 次）。
//
// 依赖约定：planStep.DependsOn 为 1-based 步骤序号；空 = 依赖前一步（保守串行，
// 与历史行为一致）。波次调度：每轮收集所有「依赖已满足」的待执行步骤并发跑
// （上限 parallelLimit），汇聚后推进 StepIdx。
func (u *UseCase) runPlanExecute(ctx context.Context, def *AgentDef, input string, rec *Recorder, st *RunState) (*RunResult, error) {
	if st == nil {
		st = newState(input)
	}
	rec.st = st

	// 计划：新任务生成；续跑任务沿用 checkpoint 里的计划（replan 后的剩余部分）
	if len(st.Steps) == 0 {
		steps, err := u.makePlan(ctx, def, input, "", rec)
		if err != nil {
			return nil, fmt.Errorf("生成计划失败: %w", err)
		}
		if len(steps) == 0 {
			// 不需要拆解：退化为单轮直答
			return u.runSimple(ctx, def, input, rec)
		}
		steps = u.checkPlan(rec, steps)
		st.Steps = steps
		rec.event(EventPlan, rec.turn, map[string]any{"steps": steps, "waves": planWaves(steps)})
	} else {
		rec.event(EventPlan, rec.turn, map[string]any{"steps": st.Steps, "resumed": true})
	}

	system, err := u.buildSystemPrompt(ctx, def, effectiveCapabilities(rec.task, def))
	if err != nil {
		return nil, err
	}

	// 续跑对齐：老格式的乱序完成记录先迁进 StepState，再把连续完成的前缀并进 Done
	st.drainStepOutputs()
	st.promoteDoneSteps()

	// 波次共享提交器：并发步骤的完成记录与快照都在同一把锁下合并到 st
	wc := newWaveCommit(st, rec.cpSeq)
	rec.commit = wc

	for st.StepIdx < len(st.Steps) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("执行被取消: %w", err)
		}
		rec.setProgress(10 + (st.StepIdx*75)/max(len(st.Steps), 1))

		// 收集本波次：依赖已满足且尚未完成的步骤（续跑时已完成的不再重跑）
		ready := readySteps(st.Steps, st.StepIdx, st.doneSteps())
		if len(ready) == 0 {
			// 依赖校验已在 checkPlan 里做过，走到这里说明状态被外部改坏：
			// 宁可报错退出，也不能挑一个依赖未满足的步骤硬跑（那正是"重复副作用"的来源）
			return nil, fmt.Errorf("%w: 计划第 %d 步依赖未满足，无法推进（可能存在环或状态损坏）", ErrInvalidDef, st.StepIdx+1)
		}
		for _, i := range ready {
			st.startStep(i)
			rec.event(EventNode, rec.turn, map[string]any{
				"node": fmt.Sprintf("step-%d", i+1), "kind": "step", "agent": st.Steps[i].Agent,
				"status": "running", "output": truncateRunes(st.Steps[i].Goal, 300),
			})
		}

		// 并发执行本波；审批挂起直接上抛，其余失败走重规划，全部成功则推进 StepIdx
		errs := u.runPlanWave(ctx, def, rec, system, input, st, wc, ready)
		if err := planApprovalPause(st, ready, errs, rec); err != nil {
			return nil, err
		}
		if failK, failIdx := earliestFailure(ready, errs); failIdx >= 0 {
			if err := u.replanFailedStep(ctx, def, input, rec, st, wc, ready, errs, failK, failIdx); err != nil {
				return nil, err
			}
			continue // 不推进 StepIdx：重试当前失败位置
		}
		promotePlanWave(rec, st)
	}

	rec.setProgress(92)
	answer, err := u.synthesizePlan(ctx, def, input, st.Done)
	if err != nil {
		return nil, err
	}
	rec.turn++
	return u.finish(rec, answer), nil
}

// runPlanWave 并发执行本波次步骤（上限 parallelLimit；每个步骤派生独立 Recorder 与循环状态）。
// 每个步骤一结束就落盘：整波跑完才落的话，中途崩溃会丢掉同波里已完成的步骤，
// 重启后它们会被重跑——发邮件、下单、改库这类副作用就会发生两次。
func (u *UseCase) runPlanWave(ctx context.Context, def *AgentDef, rec *Recorder, system, input string, st *RunState, wc *waveCommit, ready []int) []error {
	// 状态副本必须在派发前一次性克隆好：跑到一半再克隆会和
	// waveCommit 的写入撞车（并发读写同一张 map）。
	doneCtx := append([]string(nil), st.Done...)
	clones := make([]*RunState, len(ready))
	for k := range ready {
		clones[k] = st.cloneForStep()
	}
	results := make([]string, len(ready))
	errs := make([]error, len(ready))
	sem := make(chan struct{}, u.parallelLimit())
	var wg sync.WaitGroup
	for k, i := range ready {
		wg.Add(1)
		go func(k, i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[k], errs[k] = u.execPlanStep(ctx, def, rec, system, input, doneCtx, st.Steps[i], clones[k])
			switch {
			case errs[k] == nil:
				wc.recordStep(rec, i, stepDone, results[k])
			case errors.Is(errs[k], ErrApprovalNeeded), errors.Is(errs[k], ErrChildApprovalPending):
				// 挂起：这一波的其他步骤结果照常保留，重启后只重放挂起的那一步
				wc.recordStep(rec, i, stepPaused, "")
			}
		}(k, i)
	}
	wg.Wait()
	return errs
}

// planApprovalPause 审批挂起检查：审批挂起不是步骤失败，不能走重规划
// （换条路绕开审批比停下更危险），也不能推进 StepIdx（那会把没执行的步标记成完成）。
// 直接返回挂起错误，任务置 paused，批准后从这一步续跑。
func planApprovalPause(st *RunState, ready []int, errs []error, rec *Recorder) error {
	for k := range ready {
		if errors.Is(errs[k], ErrApprovalNeeded) {
			rec.event(EventPaused, rec.turn, map[string]any{
				"step":   ready[k] + 1,
				"goal":   truncateRunes(st.Steps[ready[k]].Goal, 200),
				"reason": "approval_required",
			})
			return errs[k]
		}
		if errors.Is(errs[k], ErrChildApprovalPending) {
			// 子 Agent 在等审批：父任务同样不能继续（下游步骤会缺上下文）
			return errs[k]
		}
	}
	return nil
}

// earliestFailure 找出最早（步骤下标最小）的失败结果，返回结果下标与步骤下标；
// 无失败时返回 -1, -1。
func earliestFailure(ready []int, errs []error) (resultIdx, stepIdx int) {
	resultIdx, stepIdx = -1, -1
	for k := range ready {
		if errs[k] != nil && (stepIdx < 0 || ready[k] < stepIdx) {
			resultIdx, stepIdx = k, ready[k]
		}
	}
	return resultIdx, stepIdx
}

// replanFailedStep 失败处理：取最早的失败步骤触发重规划（只重排该步之后的剩余部分；
// 乱序完成的后续步骤产出丢弃，重跑代价 < 状态错乱的代价）。
func (u *UseCase) replanFailedStep(ctx context.Context, def *AgentDef, input string, rec *Recorder, st *RunState, wc *waveCommit, ready []int, errs []error, failK, failIdx int) error {
	for k, i := range ready {
		if errs[k] != nil && i == failIdx {
			wc.recordStep(rec, i, stepFailed, "")
		}
	}
	if st.Replans >= 2 {
		return fmt.Errorf("计划第 %d 步执行失败: %w", failIdx+1, errs[failK])
	}
	st.Replans++
	rec.event(EventError, rec.turn, map[string]any{
		"message": fmt.Sprintf("第 %d 步失败，触发重规划：%v", failIdx+1, errs[failK]),
	})
	note := fmt.Sprintf("原计划第 %d 步「%s」执行失败：%v。请重新给出从该步开始的剩余步骤（已完成的不再重复），"+
		"depends_on 从这批新步骤的第 1 步开始重新编号。", failIdx+1, st.Steps[failIdx].Goal, errs[failK])
	next, perr := u.makePlan(ctx, def, input, note, rec)
	if perr != nil || len(next) == 0 {
		return fmt.Errorf("第 %d 步失败且重规划无结果: %w", failIdx+1, errs[failK])
	}
	// 新计划的依赖是「新计划内部 1-based 序号」，拼进绝对下标前必须重基，
	// 否则「新计划第 2 步依赖第 1 步」会被读成「依赖绝对下标 1」，
	// 两个本该串行的步骤会被同波并发跑。校验也必须针对拼接后的完整计划，
	// 只校验新段会把段内依赖全部误判成前向依赖。
	merged := append(append([]planStep{}, st.Steps[:failIdx]...), rebaseDeps(failIdx, next)...)
	st.Steps = u.checkPlan(rec, merged)
	st.clearStepsFrom(failIdx)
	rec.event(EventPlan, rec.turn, map[string]any{"steps": st.Steps, "revised": true})
	rec.checkpoint(fmt.Sprintf(`{"kind":"plan_step","index":%d}`, st.StepIdx))
	return nil
}

// promotePlanWave 成功收尾：按连续前缀把已完成步骤并入 Done、推进 StepIdx，
// 并补发本波完成步骤的 node done 事件与 checkpoint。
func promotePlanWave(rec *Recorder, st *RunState) {
	before := st.StepIdx
	st.promoteDoneSteps()
	for i := before; i < st.StepIdx; i++ {
		rec.event(EventNode, rec.turn, map[string]any{
			"node": fmt.Sprintf("step-%d", i+1), "kind": "step", "agent": st.Steps[i].Agent,
			"status": "done", "output": truncateRunes(st.StepState[i].Output, 800),
		})
	}
	rec.checkpoint(fmt.Sprintf(`{"kind":"plan_step","index":%d}`, st.StepIdx))
}

// readySteps 收集本波次可执行的步骤下标：依赖全部已完成，且自己还没完成。
//
//	DependsOn 非空  等这些步骤都 done（1-based，指向更早的步骤）
//	DependsOn 为空  串行语义：前一步全部完成后才启动（与历史行为一致）
//
// done 是「已完成步骤集合」而不是简单的下标前缀：并行波次里步骤会乱序完成，
// 用前缀判断会让已完成步骤被重跑。
func readySteps(steps []planStep, startIdx int, done map[int]bool) []int {
	ready := make([]int, 0, len(steps)-startIdx)
	for i := startIdx; i < len(steps); i++ {
		if done[i] {
			continue
		}
		deps := steps[i].DependsOn
		if len(deps) == 0 {
			ok := true
			for j := 0; j < i; j++ {
				if !done[j] {
					ok = false
					break
				}
			}
			if ok {
				ready = append(ready, i)
			}
			continue
		}
		ok := true
		for _, d := range deps {
			if d < 1 || !done[d-1] {
				ok = false
				break
			}
		}
		if ok {
			ready = append(ready, i)
		}
	}
	return ready
}

// checkPlan 生成/重规划后的执行计划验证：依赖非法时（越界 / 自依赖 / 前向依赖 /
// 重复依赖）把非法依赖摘掉并记一条 plan_invalid 事件。
//
// 为什么不直接失败：非法依赖只影响"能不能并发"，摘掉后退化成串行，语义仍然正确；
// 让整个任务因为模型把 depends_on 写错而失败，代价远大于慢一点。但绝不静默——
// 事件里保留原始依赖，排障时能看到模型到底写错了什么。
func (u *UseCase) checkPlan(rec *Recorder, steps []planStep) []planStep {
	bad, fixed := validatePlan(steps)
	if len(bad) == 0 {
		return steps
	}
	if rec != nil {
		rec.event(EventPlan, rec.turn, map[string]any{
			"invalid": bad,
			"steps":   steps,
			"note":    "计划依赖非法，已摘除非法依赖并退化为串行",
		})
	}
	return fixed
}

// validatePlan 校验计划结构与依赖，返回问题列表与修正后的计划。
//
// 依赖只允许指向更早的步骤（1 .. i），这是调度器的前提：readySteps 依赖
// 「更早的步骤已经完成」来判断就绪，前向依赖 / 自依赖会让它永远等不到。
func validatePlan(steps []planStep) (problems []string, fixed []planStep) {
	fixed = make([]planStep, len(steps))
	for i, s := range steps {
		fixed[i] = s
		fixed[i].DependsOn = nil
		if strings.TrimSpace(s.Goal) == "" {
			problems = append(problems, fmt.Sprintf("第 %d 步目标为空", i+1))
		}
		seen := make(map[int]bool, len(s.DependsOn))
		for _, d := range s.DependsOn {
			switch {
			case d < 1:
				problems = append(problems, fmt.Sprintf("第 %d 步依赖 %d：序号非法（从 1 开始）", i+1, d))
			case d > i:
				problems = append(problems, fmt.Sprintf("第 %d 步依赖 %d：不能依赖自己或更晚的步骤", i+1, d))
			case seen[d]:
				problems = append(problems, fmt.Sprintf("第 %d 步依赖 %d：重复声明", i+1, d))
			default:
				seen[d] = true
				fixed[i].DependsOn = append(fixed[i].DependsOn, d)
			}
		}
	}
	return problems, fixed
}

// rebaseDeps 重规划结果拼进绝对下标前重基依赖：新计划的 depends_on 是
// 「新计划内部的 1-based 序号」，偏移 base（= 被替换段的起始下标）之后才是
// 原计划里的绝对序号。不做这一步，串行依赖会被误判为已满足而并发执行。
func rebaseDeps(base int, steps []planStep) []planStep {
	out := make([]planStep, len(steps))
	for i, s := range steps {
		out[i] = s
		if len(s.DependsOn) == 0 {
			continue
		}
		deps := make([]int, 0, len(s.DependsOn))
		for _, d := range s.DependsOn {
			deps = append(deps, d+base)
		}
		out[i].DependsOn = deps
	}
	return out
}

// planWaves 静态预览波次分组（事件展示用）：贪心按依赖分层
func planWaves(steps []planStep) [][]int {
	done := 0
	waves := [][]int{}
	taken := make([]bool, len(steps))
	for done < len(steps) && len(waves) < 10 {
		wave := []int{}
		for i := range steps {
			if taken[i] {
				continue
			}
			deps := steps[i].DependsOn
			ok := true
			for _, d := range deps {
				if d < 1 || d > len(steps) || !taken[d-1] {
					ok = false
					break
				}
			}
			if ok && (len(deps) > 0 || i == done || takenBefore(i, taken)) {
				wave = append(wave, i+1)
			}
		}
		if len(wave) == 0 {
			break
		}
		for _, n := range wave {
			taken[n-1] = true
			done++
		}
		waves = append(waves, wave)
	}
	return waves
}

// takenBefore i 之前是否全部已完成（串行约定下首个未完成步骤才可入波）
func takenBefore(i int, taken []bool) bool {
	for j := 0; j < i; j++ {
		if !taken[j] {
			return false
		}
	}
	return true
}
