package skill

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// pickInstance 取实例并调度；没有注册实例时回退到技能配置的直连地址
func (u *UseCase) pickInstance(ctx context.Context, skillName string, spec ExecutionSpec, exclude map[string]struct{}) (*Instance, error) {
	instances, err := u.rt.ListInstances(ctx, skillName)
	if err != nil {
		return nil, fmt.Errorf("读取技能实例失败: %w", err)
	}
	static := staticInstance(skillName, spec)
	if len(instances) == 0 {
		if static != nil {
			// 单实例直连部署：Worker 没注册也能跑（endpoint 写在技能配置里）
			return static, nil
		}
		return nil, ErrNoWorker
	}
	if u.sched == nil {
		return &instances[0], nil
	}
	inst, err := u.sched.Pick(instances, exclude)
	if err == nil {
		return inst, nil
	}
	// 一个健康实例都没有时，退到配置里的直连地址。
	// 这条兜底不能只看「实例表为空」：Worker 换过机器后旧实例会一直躺在表里
	// （心跳过期 → offline），否则配了 endpoint 的技能会因为一条死记录永久不可用。
	if static != nil && errors.Is(err, ErrNoWorker) {
		return static, nil
	}
	return inst, err
}

// staticInstance 把技能配置里的 endpoint 包成一个虚拟实例（未配置则返回 nil）。
func staticInstance(skillName string, spec ExecutionSpec) *Instance {
	if spec.Endpoint == "" {
		return nil
	}
	return &Instance{
		ID:             "static:" + skillName,
		SkillName:      skillName,
		Endpoint:       spec.Endpoint,
		MaxConcurrency: spec.Concurrency,
		Status:         InstanceOnline,
		LastHeartbeat:  time.Now(),
	}
}

// RegisterInstance Worker 注册（同 ID 重复注册 = 更新地址与容量）
func (u *UseCase) RegisterInstance(ctx context.Context, in RegisterInstanceInput) (*Instance, error) {
	name := strings.TrimSpace(in.SkillName)
	if !validName(name) {
		return nil, ErrInvalidName
	}
	endpoint := strings.TrimRight(strings.TrimSpace(in.Endpoint), "/")
	if endpoint == "" {
		return nil, fmt.Errorf("%w: endpoint 不能为空", ErrInvalidURL)
	}
	if err := validateEndpoint(endpoint); err != nil {
		return nil, err
	}
	if u.rt == nil {
		return nil, fmt.Errorf("技能运行时未接线")
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = endpoint
	}
	maxConc := in.MaxConcurrency
	if maxConc <= 0 {
		maxConc = DefaultMaxConcurrency
	}
	weight := in.Weight
	if weight <= 0 {
		weight = 1
	}
	return u.rt.SaveInstance(ctx, Instance{
		ID:             id,
		SkillName:      name,
		Endpoint:       endpoint,
		Version:        strings.TrimSpace(in.Version),
		Region:         strings.TrimSpace(in.Region),
		Labels:         cleanTags(in.Labels),
		Weight:         weight,
		MaxConcurrency: maxConc,
		Status:         InstanceOnline,
		LastHeartbeat:  time.Now(),
	})
}

// Heartbeat 实例心跳（在途数与自报延迟）
func (u *UseCase) Heartbeat(ctx context.Context, hb InstanceHeartbeat) error {
	if u.rt == nil {
		return fmt.Errorf("技能运行时未接线")
	}
	return u.rt.Heartbeat(ctx, hb)
}

// ListInstances 实例列表（附带在线判定，前端可直接展示）
func (u *UseCase) ListInstances(ctx context.Context, skillName string) ([]Instance, error) {
	if u.rt == nil {
		return nil, fmt.Errorf("技能运行时未接线")
	}
	list, err := u.rt.ListInstances(ctx, strings.TrimSpace(skillName))
	if err != nil {
		return nil, err
	}
	if u.sched != nil {
		now := time.Now()
		for i := range list {
			if !u.sched.Online(list[i], now) && list[i].Status != InstanceOffline {
				list[i].Status = InstanceOffline
			}
		}
	}
	return list, nil
}

// DeleteInstance 摘除实例（下线 Worker）
func (u *UseCase) DeleteInstance(ctx context.Context, skillName, id string) error {
	if u.rt == nil {
		return fmt.Errorf("技能运行时未接线")
	}
	return u.rt.DeleteInstance(ctx, strings.TrimSpace(skillName), strings.TrimSpace(id))
}

// SetRuntime 注入运行时依赖（数据层构造；未注入时只有 local 模式可用）
func (u *UseCase) SetRuntime(rt RuntimeStore, worker WorkerClient) {
	u.rt = rt
	u.worker = worker
}

func instanceName(inst *Instance, resp *WorkerResponse) string {
	if resp != nil && resp.WorkerID != "" && resp.WorkerID != inst.ID {
		return inst.ID + "/" + resp.WorkerID
	}
	return inst.ID
}
