package agentfactory

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Normalize 格式化 + 基础校验（白名单校验在 UseCase 层，需要注册表）。
// 按「基础文本 → 执行图 → 标识与长度 → 能力白名单 → 角色 → 编排 → 审批 → 定时」
// 逐段归一化，保持既有的校验顺序与报错优先级。
func (in *AgentInput) Normalize(defaultMaxTurns int) error {
	if err := in.normalizeBasics(); err != nil {
		return err
	}
	if err := in.normalizeFlow(); err != nil {
		return err
	}
	if err := in.normalizeGraphType(); err != nil {
		return err
	}
	if err := in.normalizeIdentity(); err != nil {
		return err
	}
	if err := in.normalizeCapabilities(); err != nil {
		return err
	}
	if err := in.normalizeRole(); err != nil {
		return err
	}
	if err := in.normalizeOrchestration(); err != nil {
		return err
	}
	if err := in.normalizeApproval(); err != nil {
		return err
	}
	if err := in.normalizeSchedule(); err != nil {
		return err
	}
	if in.MaxTurns <= 0 {
		in.MaxTurns = defaultMaxTurns
	}
	if in.MaxTurns > 40 {
		in.MaxTurns = 40
	}
	return nil
}

// normalizeBasics 去首尾空白并校验模型来源长度。
func (in *AgentInput) normalizeBasics() error {
	in.AgentKey = strings.TrimSpace(strings.ToLower(in.AgentKey))
	in.Name = strings.TrimSpace(in.Name)
	in.Description = strings.TrimSpace(in.Description)
	in.System = strings.TrimSpace(in.System)
	in.LLMModel = strings.TrimSpace(in.LLMModel)
	in.LLMSource = strings.TrimSpace(in.LLMSource)
	if utf8.RuneCountInString(in.LLMSource) > 64 {
		return fmt.Errorf("%w: llm_source 过长（≤64 字符）", ErrInvalidDef)
	}
	return nil
}

// normalizeFlow 校验编排图文本并解析校验图结构（非法图在保存时就拒绝）。
func (in *AgentInput) normalizeFlow() error {
	in.Flow = strings.TrimSpace(in.Flow)
	if utf8.RuneCountInString(in.Flow) > 40000 {
		return fmt.Errorf("%w: 编排图过大（≤40000 字符）", ErrInvalidDef)
	}
	if g := ParseFlowGraph(in.Flow); g != nil {
		if err := g.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// normalizeGraphType 归一化执行图类型；自动图意味着「运行时由 LLM 决定架构」，
// 自动装配开关恒为真。
func (in *AgentInput) normalizeGraphType() error {
	in.GraphType = strings.TrimSpace(strings.ToLower(in.GraphType))
	if in.GraphType == "" {
		in.GraphType = GraphReact
	}
	if !ValidGraphType(in.GraphType) {
		return fmt.Errorf("%w: 执行图 %q 不支持（可选 %s）", ErrInvalidDef, in.GraphType, strings.Join(GraphTypes, " / "))
	}
	if in.GraphType == GraphAuto {
		in.AutoCompose = true
	}
	return nil
}

// normalizeIdentity 补齐并校验标识与基础文本长度。
func (in *AgentInput) normalizeIdentity() error {
	if in.AgentKey == "" && in.Name != "" {
		in.AgentKey = SlugKey(in.Name)
	}
	if !validKey(in.AgentKey) {
		return fmt.Errorf("%w: 标识 %q 需匹配小写字母开头，仅含小写字母/数字/-/_，2~64 位", ErrInvalidDef, in.AgentKey)
	}
	if in.Name == "" {
		return fmt.Errorf("%w: 名称必填", ErrInvalidDef)
	}
	if utf8.RuneCountInString(in.Name) > 64 {
		return fmt.Errorf("%w: 名称过长（≤64 字）", ErrInvalidDef)
	}
	if utf8.RuneCountInString(in.Description) > 1024 {
		return fmt.Errorf("%w: 描述过长（≤1024 字）", ErrInvalidDef)
	}
	if utf8.RuneCountInString(in.System) > 6000 {
		return fmt.Errorf("%w: 角色提示词过长（≤6000 字）", ErrInvalidDef)
	}
	if utf8.RuneCountInString(in.LLMModel) > 128 {
		return fmt.Errorf("%w: 模型名过长", ErrInvalidDef)
	}
	return nil
}

// normalizeCapabilities 清洗能力白名单与中间件并校验沙箱边界。
func (in *AgentInput) normalizeCapabilities() error {
	in.Capabilities = cleanStrings(in.Capabilities)
	if len(in.Capabilities) > 64 {
		return fmt.Errorf("%w: 能力白名单过多（≤64 项）", ErrInvalidDef)
	}
	in.Middlewares = cleanStrings(in.Middlewares)
	for _, m := range in.Middlewares {
		if m != MiddlewareAudit {
			return fmt.Errorf("%w: 未知中间件 %q", ErrInvalidDef, m)
		}
	}
	// 护栏 4：沙箱 Agent 不允许委派能力（权限最小化，防绕过隔离）
	return in.ValidateSandboxCaps()
}

// normalizeRole 归一化角色。
func (in *AgentInput) normalizeRole() error {
	in.Role = strings.ToLower(strings.TrimSpace(in.Role))
	if in.Role == "" {
		in.Role = RoleRoot
	}
	if !ValidRole(in.Role) {
		return fmt.Errorf("%w: 角色 %q 不支持（可选 root / sub / supervisor / risk）", ErrInvalidDef, in.Role)
	}
	return nil
}

// normalizeOrchestration 归一化编排方式与协作成员。
// 只有根 Agent 具备「编排 / 定时」语义；其他角色忽略这些字段，避免误配。
func (in *AgentInput) normalizeOrchestration() error {
	in.Orchestration = strings.ToLower(strings.TrimSpace(in.Orchestration))
	if in.Orchestration == "" {
		in.Orchestration = OrchestrationAuto
	}
	if !ValidOrchestration(in.Orchestration) {
		return fmt.Errorf("%w: 编排方式 %q 不支持（可选 auto / serial / parallel）", ErrInvalidDef, in.Orchestration)
	}
	in.Members = lowerKeys(cleanStrings(in.Members))
	if len(in.Members) > 20 {
		return fmt.Errorf("%w: 协作成员过多（≤20 个）", ErrInvalidDef)
	}
	for _, m := range in.Members {
		if m == in.AgentKey {
			return fmt.Errorf("%w: 协作成员不能包含自身（%s）", ErrInvalidDef, m)
		}
	}
	in.SupervisorKey = strings.ToLower(strings.TrimSpace(in.SupervisorKey))
	in.RiskAgentKey = strings.ToLower(strings.TrimSpace(in.RiskAgentKey))
	in.SupervisionScope = lowerKeys(cleanStrings(in.SupervisionScope))
	if in.Role != RoleRoot {
		in.Members = nil
		in.AutoRun = false
		in.CronExpr = ""
		in.CronInput = ""
	}
	if in.SupervisorKey != "" && in.SupervisorKey == in.AgentKey {
		return fmt.Errorf("%w: 监察 Agent 不能是自己", ErrInvalidDef)
	}
	if in.RiskAgentKey != "" && in.RiskAgentKey == in.AgentKey {
		return fmt.Errorf("%w: 风险评估 Agent 不能是自己", ErrInvalidDef)
	}
	return nil
}

// normalizeApproval 归一化人工审批（O3）相关配置。
func (in *AgentInput) normalizeApproval() error {
	in.RequireApproval = cleanStrings(in.RequireApproval)
	if in.ApprovalTimeoutHours < 0 {
		in.ApprovalTimeoutHours = 0
	}
	if in.ApprovalTimeoutHours > 24*30 {
		return fmt.Errorf("%w: 审批超时不能超过 720 小时", ErrInvalidDef)
	}
	in.RiskPauseLevel = strings.ToLower(strings.TrimSpace(in.RiskPauseLevel))
	switch in.RiskPauseLevel {
	case "", "none", "high":
	default:
		return fmt.Errorf("%w: risk_pause_level 仅支持 none / high", ErrInvalidDef)
	}
	return nil
}

// normalizeSchedule 归一化后台自动运行（cron）配置。
func (in *AgentInput) normalizeSchedule() error {
	in.CronExpr = strings.TrimSpace(in.CronExpr)
	in.CronInput = strings.TrimSpace(in.CronInput)
	if !in.AutoRun {
		return nil
	}
	if in.CronExpr == "" {
		return fmt.Errorf("%w: 开启后台自动运行需填写 cron 表达式（如 0 9 * * *）", ErrInvalidDef)
	}
	if err := ValidateCron(in.CronExpr); err != nil {
		return fmt.Errorf("%w: cron 表达式不合法: %v", ErrInvalidDef, err)
	}
	if in.CronInput == "" {
		return fmt.Errorf("%w: 开启后台自动运行需填写定时运行的输入内容", ErrInvalidDef)
	}
	if utf8.RuneCountInString(in.CronInput) > 4000 {
		return fmt.Errorf("%w: 定时输入过长（≤4000 字）", ErrInvalidDef)
	}
	return nil
}

// ValidateSandboxCaps 沙箱能力边界校验：沙箱 Agent 的白名单里不能出现
// 委派能力（agent:<agent_key>），否则沙箱内 Agent 可以借委派绕开隔离。
// 报错给出两条可执行出路，避免用户卡在保存按钮上。
func (in AgentInput) ValidateSandboxCaps() error {
	if !in.Sandbox {
		return nil
	}
	for _, c := range in.Capabilities {
		if strings.HasPrefix(c, CapAgentPrefix) {
			return fmt.Errorf("%w: 沙箱 Agent 不能包含委派能力 %s（取消勾选「沙箱灰度」后可委派，或从能力白名单移除该项）", ErrInvalidDef, c)
		}
	}
	return nil
}

// SlugKey 把名称转成合法 key（用于 LLM 起名不规范时兜底）
func SlugKey(name string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func validKey(k string) bool {
	if n := len(k); n < 2 || n > 64 {
		return false
	}
	for i, r := range k {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
			if i == 0 {
				return false
			}
		case r == '-' || r == '_':
		default:
			return false
		}
	}
	return true
}

func cleanStrings(list []string) []string {
	out := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// lowerKeys 统一小写（agent_key 大小写不敏感）
func lowerKeys(list []string) []string {
	for i, s := range list {
		list[i] = strings.ToLower(strings.TrimSpace(s))
	}
	return list
}
