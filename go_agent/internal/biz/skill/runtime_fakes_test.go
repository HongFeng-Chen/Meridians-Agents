package skill

import (
	"context"
	"go_agent/internal/pkg/egress"
	"sync"
	"testing"
	"time"
)

type fakeStore struct {
	mu        sync.Mutex
	instances map[string][]Instance
	execs     map[string]*Execution
	order     []string
}

func newFakeStore() *fakeStore {
	return &fakeStore{instances: map[string][]Instance{}, execs: map[string]*Execution{}}
}

func (s *fakeStore) SaveInstance(_ context.Context, in Instance) (*Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.LastHeartbeat.IsZero() {
		in.LastHeartbeat = time.Now()
	}
	if in.Status == "" {
		in.Status = InstanceOnline
	}
	list := s.instances[in.SkillName]
	for i := range list {
		if list[i].ID == in.ID {
			in.Successes = list[i].Successes
			list[i] = in
			s.instances[in.SkillName] = list
			cp := in
			return &cp, nil
		}
	}
	s.instances[in.SkillName] = append(list, in)
	cp := in
	return &cp, nil
}

func (s *fakeStore) ListInstances(_ context.Context, skillName string) ([]Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.instances[skillName]
	out := make([]Instance, len(list))
	copy(out, list)
	return out, nil
}

func (s *fakeStore) GetInstance(_ context.Context, skillName, id string) (*Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, inst := range s.instances[skillName] {
		if inst.ID == id {
			cp := inst
			return &cp, nil
		}
	}
	return nil, ErrNoWorker
}

func (s *fakeStore) DeleteInstance(_ context.Context, skillName, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.instances[skillName]
	for i := range list {
		if list[i].ID == id {
			s.instances[skillName] = append(list[:i], list[i+1:]...)
			return nil
		}
	}
	return ErrNoWorker
}

func (s *fakeStore) Heartbeat(_ context.Context, hb InstanceHeartbeat) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.instances[hb.SkillName]
	for i := range list {
		if list[i].ID == hb.ID {
			list[i].Inflight = hb.Inflight
			list[i].LastHeartbeat = time.Now()
			if hb.Status != "" {
				list[i].Status = hb.Status
			}
			if hb.LatencyMS > 0 {
				list[i].LatencyMS = hb.LatencyMS
			}
			return nil
		}
	}
	return ErrNoWorker
}

func (s *fakeStore) RecordResult(_ context.Context, skillName, instanceID string, ok bool, latencyMS int64, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.instances[skillName]
	for i := range list {
		if list[i].ID != instanceID {
			continue
		}
		if ok {
			list[i].Failures = 0
			list[i].Successes++
			list[i].LastError = ""
			if latencyMS > 0 {
				list[i].LatencyMS = latencyMS
			}
		} else {
			list[i].Failures++
			list[i].LastError = errMsg
		}
	}
	return nil
}

func (s *fakeStore) CreateExecution(_ context.Context, e *Execution) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *e
	s.execs[e.ID] = &cp
	s.order = append(s.order, e.ID)
	return nil
}

func (s *fakeStore) GetExecution(_ context.Context, id string) (*Execution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.execs[id]
	if !ok {
		return nil, ErrExecutionNotFound
	}
	cp := *e
	return &cp, nil
}

func (s *fakeStore) UpdateExecution(_ context.Context, e *Execution) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.execs[e.ID]; !ok {
		return ErrExecutionNotFound
	}
	cp := *e
	s.execs[e.ID] = &cp
	return nil
}

func (s *fakeStore) ListExecutions(_ context.Context, f ExecutionFilter) ([]Execution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Execution, 0, len(s.order))
	for _, id := range s.order {
		e := s.execs[id]
		if f.SkillName != "" && e.SkillName != f.SkillName {
			continue
		}
		if f.Status != "" && e.Status != f.Status {
			continue
		}
		out = append(out, *e)
	}
	return out, nil
}

func (s *fakeStore) FindExecutionByKey(_ context.Context, tenantID, skillName, key string) (*Execution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tenant := tenantID
	if tenant == "" {
		tenant = "public"
	}
	for _, id := range s.order {
		e := s.execs[id]
		et := e.TenantID
		if et == "" {
			et = "public"
		}
		if e.SkillName == skillName && e.IdempotencyKey == key && e.Status == ExecSucceeded && et == tenant {
			cp := *e
			return &cp, nil
		}
	}
	return nil, ErrExecutionNotFound
}

func (s *fakeStore) ClaimQueued(_ context.Context, limit int, lease time.Duration) ([]Execution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Execution, 0, limit)
	for _, id := range s.order {
		if len(out) >= limit {
			break
		}
		e := s.execs[id]
		if e.Status != ExecQueued {
			continue
		}
		now := time.Now()
		e.Status = ExecRunning
		e.StartedAt = &now
		l := now.Add(lease)
		e.LeaseUntil = &l
		out = append(out, *e)
	}
	return out, nil
}

func (s *fakeStore) RequeueStale(_ context.Context, before time.Time, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, id := range s.order {
		if n >= limit {
			break
		}
		e := s.execs[id]
		if e.Status == ExecRunning && e.LeaseUntil != nil && e.LeaseUntil.Before(before) {
			e.Status = ExecQueued
			e.LeaseUntil = nil
			n++
		}
	}
	return n, nil
}

func (s *fakeStore) PurgeExecutions(_ context.Context, _ time.Time, _ int) (int, error) {
	return 0, nil
}

type fakeWorker struct {
	mu    sync.Mutex
	calls []WorkerRequest
	// handler 按尝试次数决定行为：nil 表示成功并回显 input
	handler func(n int, req WorkerRequest) (*WorkerResponse, error)
}

func (w *fakeWorker) Execute(_ context.Context, inst Instance, req WorkerRequest) (*WorkerResponse, error) {
	w.mu.Lock()
	w.calls = append(w.calls, req)
	n := len(w.calls)
	w.mu.Unlock()
	if w.handler != nil {
		return w.handler(n, req)
	}
	return &WorkerResponse{
		TaskID: req.TaskID, ExecutionID: req.ExecutionID, Success: true,
		Output:   map[string]any{"echo": req.Input["q"], "worker": inst.ID},
		WorkerID: inst.ID,
	}, nil
}

func (w *fakeWorker) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.calls)
}

// allowPrivateEgress 测试里放行回环/私网：Worker 地址基本都是 127.0.0.1 或集群内 10.x，
// 生产环境的出站策略由 EGRESS_ALLOW_PRIVATE* 控制（默认拒绝），这里只测运行时逻辑。
func allowPrivateEgress(t *testing.T) {
	t.Helper()
	prev := egress.CurrentPolicy()
	egress.SetPolicy(egress.Policy{AllowPrivate: true, MaxRedirects: 5})
	t.Cleanup(func() { egress.SetPolicy(prev) })
}

// newRuntimeCase 构造一个带运行时依赖的用例（技能库为内存 fakeRepo）
func newRuntimeCase(t *testing.T, skills ...*Skill) (*UseCase, *fakeRepo, *fakeStore, *fakeWorker) {
	t.Helper()
	allowPrivateEgress(t)
	repo := newFakeRepo()
	for _, s := range skills {
		cp := *s
		repo.items[s.Name] = &cp
	}
	uc, err := New(repo, nil, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	store := newFakeStore()
	worker := &fakeWorker{}
	uc.SetRuntime(store, worker)
	return uc, repo, store, worker
}

func remoteSkill(name string, spec ExecutionSpec) *Skill {
	return &Skill{
		Name: name, Version: "1.0.0", Title: name, Enabled: true,
		Content: "# " + name, Execution: spec,
	}
}
