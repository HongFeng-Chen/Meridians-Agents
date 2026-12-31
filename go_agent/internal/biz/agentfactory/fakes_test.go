package agentfactory

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

type fakeRepo struct {
	mu      sync.Mutex
	defs    map[uint64]AgentDef
	nextDef uint64
	tasks   map[uint64]Task
	nextTsk uint64
	events  []TaskEvent
	nextEvt uint64
	// checkpoints 步骤级快照（O2/O3 测试断言用）
	checkpoints []TaskCheckpoint
	// transitionHook 在 TransitionTask 判定前执行一次（模拟并发写：
	// 状态在「读」与「CAS 写」之间被别的请求改掉）
	transitionHook func()
	// transitionFroms 每次 CAS 的源状态集合，用于断言「没有无守卫的状态写入」
	transitionFroms [][]string
	// snapshots 配置快照（P3）：内存 map + 自增 ID
	snapshots map[uint64]Snapshot
	snapSeq   uint64
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{defs: map[uint64]AgentDef{}, tasks: map[uint64]Task{}}
}

func (r *fakeRepo) ListDefs(_ context.Context, f DefFilter) ([]AgentDef, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]AgentDef, 0)
	for _, d := range r.defs {
		if f.Enabled != nil && d.Enabled != *f.Enabled {
			continue
		}
		if f.Source != "" && d.Source != f.Source {
			continue
		}
		if len(f.IDs) > 0 {
			found := false
			for _, id := range f.IDs {
				if d.ID == id {
					found = true
				}
			}
			if !found {
				continue
			}
		}
		if f.Keyword != "" && !strings.Contains(d.Name+d.AgentKey+d.Description, f.Keyword) {
			continue
		}
		out = append(out, d)
	}
	if len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (r *fakeRepo) GetDef(_ context.Context, id uint64) (*AgentDef, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.defs[id]
	if !ok {
		return nil, ErrDefNotFound
	}
	return &d, nil
}

func (r *fakeRepo) GetDefByKey(_ context.Context, key string) (*AgentDef, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range r.defs {
		if d.AgentKey == key {
			cp := d
			return &cp, nil
		}
	}
	return nil, nil
}

func (r *fakeRepo) CountDefs(_ context.Context) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return int64(len(r.defs)), nil
}

func (r *fakeRepo) CreateDef(_ context.Context, def *AgentDef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextDef++
	def.ID = r.nextDef
	r.defs[def.ID] = *def
	return nil
}

func (r *fakeRepo) UpdateDef(_ context.Context, def *AgentDef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.defs[def.ID]; !ok {
		return ErrDefNotFound
	}
	r.defs[def.ID] = *def
	return nil
}

func (r *fakeRepo) DeleteDef(_ context.Context, id uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.defs, id)
	return nil
}

func (r *fakeRepo) SetDefEnabled(_ context.Context, id uint64, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.defs[id]
	if !ok {
		return ErrDefNotFound
	}
	d.Enabled = enabled
	r.defs[id] = d
	return nil
}

func (r *fakeRepo) MarkDefsVectorized(_ context.Context, ids []uint64, ok bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		d, exists := r.defs[id]
		if exists {
			d.Vectorized = ok
			r.defs[id] = d
		}
	}
	return nil
}

func (r *fakeRepo) UpdateDefSchedule(_ context.Context, id uint64, next, last time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, exists := r.defs[id]
	if !exists {
		return nil
	}
	d.NextRunAt = next
	if !last.IsZero() {
		d.LastRunAt = last
	}
	r.defs[id] = d
	return nil
}

func (r *fakeRepo) CreateTask(_ context.Context, t *Task) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextTsk++
	t.ID = r.nextTsk
	r.tasks[t.ID] = *t
	return nil
}

func (r *fakeRepo) SaveTask(_ context.Context, t *Task) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tasks[t.ID]; !ok {
		return ErrTaskNotFound
	}
	r.tasks[t.ID] = *t
	return nil
}

func (r *fakeRepo) CreateSnapshot(_ context.Context, snap *Snapshot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snapSeq++
	snap.ID = r.snapSeq
	if r.snapshots == nil {
		r.snapshots = map[uint64]Snapshot{}
	}
	r.snapshots[snap.ID] = *snap
	return nil
}

func (r *fakeRepo) GetSnapshot(_ context.Context, id uint64) (*Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap, ok := r.snapshots[id]
	if !ok {
		return nil, nil
	}
	return &snap, nil
}

func (r *fakeRepo) LatestSnapshot(_ context.Context, agentDefID uint64) (*Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var latest *Snapshot
	for id, snap := range r.snapshots {
		if snap.AgentDefID != agentDefID {
			continue
		}
		cp := snap
		if latest == nil || id > latest.ID {
			latest = &cp
		}
	}
	return latest, nil
}

func (r *fakeRepo) ListSnapshots(_ context.Context, agentDefID uint64, limit int) ([]Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Snapshot, 0)
	for _, snap := range r.snapshots {
		if snap.AgentDefID == agentDefID {
			out = append(out, snap)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *fakeRepo) ClaimTask(_ context.Context, id uint64, lease Lease) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[id]
	if !ok {
		return false, nil
	}
	if t.Status != TaskPending {
		return false, nil
	}
	t.Status = TaskRunning
	if t.StartedAt.IsZero() {
		t.StartedAt = time.Now()
	}
	if lease.Attempt > 0 {
		t.Attempt = lease.Attempt
	} else {
		t.Attempt++
	}
	t.LeaseOwner = lease.Owner
	t.LeaseExpiresAt = lease.ExpiresAt
	t.DeadlineAt = lease.Deadline
	t.NextAttemptAt = time.Time{}
	r.tasks[id] = t
	return true, nil
}

func (r *fakeRepo) RenewLease(_ context.Context, id uint64, owner string, expiresAt time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[id]
	if !ok || t.Status != TaskRunning {
		return false, nil
	}
	if owner != "" && t.LeaseOwner != owner {
		return false, nil
	}
	t.LeaseExpiresAt = expiresAt
	r.tasks[id] = t
	return true, nil
}

func (r *fakeRepo) ListExpiredLeases(_ context.Context, now time.Time, limit int) ([]Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Task, 0)
	for _, t := range r.tasks {
		if t.Status != TaskRunning || t.LeaseOwner == "" {
			continue
		}
		if t.LeaseExpiresAt.IsZero() || !t.LeaseExpiresAt.Before(now) {
			continue
		}
		out = append(out, t)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *fakeRepo) ListOverdueTasks(_ context.Context, now time.Time, limit int) ([]Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Task, 0)
	for _, t := range r.tasks {
		if t.Status != TaskRunning || t.DeadlineAt.IsZero() || !t.DeadlineAt.Before(now) {
			continue
		}
		out = append(out, t)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *fakeRepo) PromoteRetryWait(_ context.Context, now time.Time, limit int) ([]uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]uint64, 0)
	for id, t := range r.tasks {
		if t.Status != TaskRetryWait {
			continue
		}
		if !t.NextAttemptAt.IsZero() && t.NextAttemptAt.After(now) {
			continue
		}
		t.Status = TaskPending
		t.NextAttemptAt = time.Time{}
		r.tasks[id] = t
		ids = append(ids, id)
		if limit > 0 && len(ids) >= limit {
			break
		}
	}
	return ids, nil
}

// ListDeadLetters 伪实现里「归档」不迁表，按终态 + 死信原因过滤
func (r *fakeRepo) ListDeadLetters(_ context.Context, tenantID string, limit int) ([]Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Task, 0)
	for _, t := range r.tasks {
		if t.DeadLetterReason == "" {
			continue
		}
		if tenantID != "" && tenantOrDefault(t.TenantID) != tenantID {
			continue
		}
		out = append(out, t)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *fakeRepo) ListTasks(_ context.Context, f TaskFilter) ([]Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Task, 0)
	for _, t := range r.tasks {
		if f.Status != "" && t.Status != f.Status {
			continue
		}
		if f.ParentTaskID > 0 && t.ParentTaskID != f.ParentTaskID {
			continue
		}
		// 租户/用户过滤同仓储口径：空归属按默认域处理
		if f.TenantID != "" && tenantOrDefault(t.TenantID) != f.TenantID {
			continue
		}
		if f.UserID != "" && ownerOrDefault(t.UserID) != f.UserID {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}

// tenantOrDefault / ownerOrDefault 空归属按默认域处理（历史数据兼容）
func tenantOrDefault(v string) string {
	if v == "" {
		return "public"
	}
	return v
}

func ownerOrDefault(v string) string {
	if v == "" {
		return "default"
	}
	return v
}

func (r *fakeRepo) GetTask(_ context.Context, id uint64) (*Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[id]
	if !ok {
		return nil, ErrTaskNotFound
	}
	return &t, nil
}

func (r *fakeRepo) CountTasksByStatus(_ context.Context) (map[string]int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]int64{}
	for _, t := range r.tasks {
		out[t.Status]++
	}
	return out, nil
}

func (r *fakeRepo) SaveCheckpoint(_ context.Context, cp *TaskCheckpoint) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp.ID = uint64(len(r.checkpoints) + 1)
	r.checkpoints = append(r.checkpoints, *cp)
	return nil
}

func (r *fakeRepo) LatestCheckpoint(_ context.Context, taskID uint64) (*TaskCheckpoint, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var latest *TaskCheckpoint
	for i := range r.checkpoints {
		if r.checkpoints[i].TaskID == taskID {
			latest = &r.checkpoints[i]
		}
	}
	if latest == nil {
		return nil, nil
	}
	cp := *latest
	return &cp, nil
}

func (r *fakeRepo) TrimCheckpoints(_ context.Context, taskID uint64, keep int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if keep <= 0 {
		kept := r.checkpoints[:0]
		for _, c := range r.checkpoints {
			if c.TaskID != taskID {
				kept = append(kept, c)
			}
		}
		r.checkpoints = kept
		return nil
	}
	// 按 ID 保留最近 keep 条（测试数据量小，直接线性数）
	counts := map[uint64]int{}
	for _, c := range r.checkpoints {
		if c.TaskID == taskID {
			counts[taskID]++
		}
	}
	drop := counts[taskID] - keep
	if drop <= 0 {
		return nil
	}
	kept := r.checkpoints[:0]
	for _, c := range r.checkpoints {
		if c.TaskID == taskID && drop > 0 {
			drop--
			continue
		}
		kept = append(kept, c)
	}
	r.checkpoints = kept
	return nil
}

func (r *fakeRepo) FinishTask(_ context.Context, t *Task) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tasks[t.ID]; !ok {
		return ErrTaskNotFound
	}
	r.tasks[t.ID] = *t
	return nil
}

// TransitionTask 模拟 SQL 的 CAS：源状态不匹配时一行都不改
func (r *fakeRepo) TransitionTask(_ context.Context, id uint64, from []string, t *Task) (bool, error) {
	r.mu.Lock()
	r.transitionFroms = append(r.transitionFroms, from)
	hook := r.transitionHook
	r.transitionHook = nil // 只触发一次
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.tasks[id]
	if !ok {
		return false, nil
	}
	if len(from) > 0 {
		matched := false
		for _, f := range from {
			if cur.Status == f {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}
	r.tasks[id] = *t
	return true, nil
}

func (r *fakeRepo) ReviveTask(_ context.Context, t *Task) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Status = TaskPending
	r.tasks[t.ID] = *t
	return nil
}

func (r *fakeRepo) AddEvent(_ context.Context, e *TaskEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextEvt++
	e.ID = r.nextEvt
	r.events = append(r.events, *e)
	return nil
}

func (r *fakeRepo) ListEvents(_ context.Context, taskID uint64, limit int) ([]TaskEvent, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]TaskEvent, 0)
	for _, e := range r.events {
		if e.TaskID == taskID {
			out = append(out, e)
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *fakeRepo) taskIDsByParent(parent uint64) []uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []uint64{}
	for _, t := range r.tasks {
		if t.ParentTaskID == parent {
			out = append(out, t.ID)
		}
	}
	return out
}

func (r *fakeRepo) eventTypes(taskID uint64) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []string{}
	for _, e := range r.events {
		if e.TaskID == taskID {
			out = append(out, e.Type)
		}
	}
	return out
}
