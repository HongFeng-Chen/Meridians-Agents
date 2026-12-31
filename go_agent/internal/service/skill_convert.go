package service

import (
	"encoding/json"
	v1 "go_agent/api/skill/v1"
	"go_agent/internal/biz/skill"
)

// toSkill 技能详情。列表接口不返回 SKILL.md 与文件正文（withBody=false），
// 避免一次拉几百个技能的全文。
func toSkill(sk *skill.Skill, withBody bool) *v1.Skill {
	if sk == nil {
		return nil
	}
	out := &v1.Skill{
		Name:        sk.Name,
		Version:     sk.Version,
		Title:       sk.Title,
		Description: sk.Description,
		Category:    sk.Category,
		Tags:        sk.Tags,
		Source:      sk.Source,
		SourceUrl:   sk.SourceURL,
		Enabled:     sk.Enabled,
		Checksum:    sk.Checksum,
		FileCount:   int32(sk.FileCount),
		Size:        int32(sk.Size),
		InstalledAt: sk.InstalledAt.Format(timeLayout),
		UpdatedAt:   sk.UpdatedAt.Format(timeLayout),
		Execution:   toSpecPB(sk.Execution),
		OwnerId:     sk.OwnerID,
		TenantId:    sk.TenantID,
	}
	if withBody {
		out.Content = sk.Content
		if len(sk.Files) > 0 {
			out.Files = make([]*v1.File, 0, len(sk.Files))
			for _, f := range sk.Files {
				out.Files = append(out.Files, &v1.File{Path: f.Path, Content: f.Content, Size: int32(f.Size)})
			}
		}
	}
	return out
}

func toHub(h skill.Hub) *v1.Hub {
	return &v1.Hub{
		Name:        h.Name,
		BaseUrl:     h.BaseURL,
		HasToken:    h.HasToken,
		Enabled:     h.Enabled,
		IsDefault:   h.IsDefault,
		Description: h.Description,
		CreatedAt:   h.CreatedAt.Format(timeLayout),
		UpdatedAt:   h.UpdatedAt.Format(timeLayout),
	}
}

func toHubSkills(list []skill.HubSkill) *v1.SearchHubSkillsReply {
	out := &v1.SearchHubSkillsReply{Skills: make([]*v1.HubSkill, 0, len(list)), Total: int32(len(list))}
	for _, s := range list {
		out.Skills = append(out.Skills, &v1.HubSkill{
			Name:        s.Name,
			Version:     s.Version,
			Title:       s.Title,
			Description: s.Description,
			Category:    s.Category,
			Tags:        s.Tags,
			Downloads:   int32(s.Downloads),
			Installed:   s.Installed,
			Hub:         s.Hub,
		})
	}
	return out
}

func toSpecPB(spec skill.ExecutionSpec) *v1.SkillExecutionSpec {
	n := spec.Normalized()
	return &v1.SkillExecutionSpec{
		Mode:           n.Mode,
		Protocol:       n.Protocol,
		Endpoint:       n.Endpoint,
		InputSchema:    n.InputSchema,
		OutputSchema:   n.OutputSchema,
		TimeoutSec:     int32(n.TimeoutSec),
		Retry:          int32(n.Retry),
		Concurrency:    int32(n.Concurrency),
		Idempotent:     n.Idempotent,
		RequiredScopes: n.RequiredScopes,
		Handler:        n.Handler,
	}
}

// fromSpecPB 协议 → 领域；nil 表示「沿用已安装的执行配置」
func fromSpecPB(in *v1.SkillExecutionSpec) *skill.ExecutionSpec {
	if in == nil {
		return nil
	}
	return &skill.ExecutionSpec{
		Mode:           in.GetMode(),
		Protocol:       in.GetProtocol(),
		Endpoint:       in.GetEndpoint(),
		InputSchema:    in.GetInputSchema(),
		OutputSchema:   in.GetOutputSchema(),
		TimeoutSec:     int(in.GetTimeoutSec()),
		Retry:          int(in.GetRetry()),
		Concurrency:    int(in.GetConcurrency()),
		Idempotent:     in.GetIdempotent(),
		RequiredScopes: in.GetRequiredScopes(),
		Handler:        in.GetHandler(),
	}
}

func toInstance(inst *skill.Instance) *v1.SkillInstance {
	if inst == nil {
		return nil
	}
	return &v1.SkillInstance{
		Id:             inst.ID,
		SkillName:      inst.SkillName,
		Endpoint:       inst.Endpoint,
		Version:        inst.Version,
		Region:         inst.Region,
		Labels:         inst.Labels,
		Weight:         int32(inst.Weight),
		MaxConcurrency: int32(inst.MaxConcurrency),
		Inflight:       int32(inst.Inflight),
		Status:         inst.Status,
		LastHeartbeat:  formatTime(inst.LastHeartbeat),
		LatencyMs:      inst.LatencyMS,
		Failures:       int32(inst.Failures),
		Successes:      inst.Successes,
		LastError:      inst.LastError,
	}
}

func toExecution(e *skill.Execution) *v1.SkillExecution {
	if e == nil {
		return nil
	}
	return &v1.SkillExecution{
		Id:             e.ID,
		TaskId:         e.TaskID,
		SkillName:      e.SkillName,
		SkillVersion:   e.SkillVersion,
		Mode:           e.Mode,
		Status:         e.Status,
		TenantId:       e.TenantID,
		UserId:         e.UserID,
		AgentKey:       e.AgentKey,
		SessionId:      e.SessionID,
		IdempotencyKey: e.IdempotencyKey,
		Input:          e.Input,
		Output:         e.Output,
		Error:          e.Error,
		WorkerId:       e.WorkerID,
		Attempts:       int32(e.Attempts),
		LatencyMs:      e.LatencyMS,
		TraceId:        e.TraceID,
		QueuedAt:       formatTimePtr(e.QueuedAt),
		StartedAt:      formatTimePtr(e.StartedAt),
		FinishedAt:     formatTimePtr(e.FinishedAt),
		CreatedAt:      formatTime(e.CreatedAt),
	}
}

// marshalMap 输出 JSON（nil/序列化失败都退化为空串：这是展示字段，不该影响主流程）
func marshalMap(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(raw)
}
