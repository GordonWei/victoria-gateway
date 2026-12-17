package main

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
)

// boundedTaskStore is an in-memory taskstore.Store that keeps at most max
// tasks: when a new task would go over, the least recently updated
// finished task is dropped (a running one is never dropped; if every task
// is running, Create is refused). The SDK's own InMemory store never
// forgets a task, which for a long-running server is a slow leak.
//
// Like InMemory, a task belongs to the caller that created it: another
// caller asking for it gets "task not found".
type boundedTaskStore struct {
	mu    sync.Mutex
	max   int
	tasks map[a2a.TaskID]*boundedTask
	now   func() time.Time
}

type boundedTask struct {
	task    *a2a.Task
	version taskstore.TaskVersion
	user    string
	updated time.Time
}

var _ taskstore.Store = (*boundedTaskStore)(nil)

func newBoundedTaskStore(max int) *boundedTaskStore {
	return &boundedTaskStore{max: max, tasks: map[a2a.TaskID]*boundedTask{}, now: time.Now}
}

func taskUser(ctx context.Context) (string, error) {
	if cc, ok := a2asrv.CallContextFrom(ctx); ok && cc.User != nil {
		return cc.User.Name, nil
	}
	return "", a2a.ErrUnauthenticated
}

// copyTask deep-copies through JSON, the form the task is served in.
func copyTask(t *a2a.Task) (*a2a.Task, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	var out a2a.Task
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *boundedTaskStore) Create(ctx context.Context, task *a2a.Task) (taskstore.TaskVersion, error) {
	if task == nil || task.ID == "" {
		return taskstore.TaskVersionMissing, a2a.ErrInvalidParams
	}
	user, err := taskUser(ctx)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	cp, err := copyTask(task)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tasks[task.ID]; ok {
		return taskstore.TaskVersionMissing, taskstore.ErrTaskAlreadyExists
	}
	if len(s.tasks) >= s.max && !s.evictOneLocked() {
		return taskstore.TaskVersionMissing, a2a.ErrServerError
	}
	s.tasks[task.ID] = &boundedTask{task: cp, version: 1, user: user, updated: s.now()}
	return 1, nil
}

// evictOneLocked drops the least recently updated finished task.
func (s *boundedTaskStore) evictOneLocked() bool {
	var oldest a2a.TaskID
	var oldestAt time.Time
	for id, t := range s.tasks {
		if !t.task.Status.State.Terminal() {
			continue
		}
		if oldest == "" || t.updated.Before(oldestAt) {
			oldest, oldestAt = id, t.updated
		}
	}
	if oldest == "" {
		return false
	}
	delete(s.tasks, oldest)
	return true
}

func (s *boundedTaskStore) Update(ctx context.Context, req *taskstore.UpdateRequest) (taskstore.TaskVersion, error) {
	if req == nil || req.Task == nil {
		return taskstore.TaskVersionMissing, a2a.ErrInvalidParams
	}
	user, err := taskUser(ctx)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	cp, err := copyTask(req.Task)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[req.Task.ID]
	if !ok || t.user != user {
		return taskstore.TaskVersionMissing, a2a.ErrTaskNotFound
	}
	if req.PrevVersion != taskstore.TaskVersionMissing && t.version != req.PrevVersion {
		return taskstore.TaskVersionMissing, taskstore.ErrConcurrentModification
	}
	t.task, t.version, t.updated = cp, t.version+1, s.now()
	return t.version, nil
}

func (s *boundedTaskStore) Get(ctx context.Context, id a2a.TaskID) (*taskstore.StoredTask, error) {
	user, err := taskUser(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	t, ok := s.tasks[id]
	var task *a2a.Task
	var version taskstore.TaskVersion
	if ok {
		task, version = t.task, t.version
	}
	s.mu.Unlock()
	if !ok || t.user != user {
		return nil, a2a.ErrTaskNotFound
	}
	cp, err := copyTask(task)
	if err != nil {
		return nil, err
	}
	return &taskstore.StoredTask{Task: cp, Version: version, User: user}, nil
}

// List returns the caller's tasks, most recently updated first. Paging
// is not supported: max_tasks keeps the list short.
func (s *boundedTaskStore) List(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	user, err := taskUser(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	var mine []*boundedTask
	for _, t := range s.tasks {
		if t.user != user {
			continue
		}
		if req != nil && req.ContextID != "" && t.task.ContextID != req.ContextID {
			continue
		}
		mine = append(mine, t)
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].updated.After(mine[j].updated) })
	out := make([]*a2a.Task, 0, len(mine))
	for _, t := range mine {
		out = append(out, t.task)
	}
	s.mu.Unlock()
	resp := &a2a.ListTasksResponse{}
	for _, t := range out {
		cp, err := copyTask(t)
		if err != nil {
			return nil, err
		}
		resp.Tasks = append(resp.Tasks, cp)
	}
	resp.TotalSize = len(resp.Tasks)
	resp.PageSize = len(resp.Tasks)
	return resp, nil
}

func (s *boundedTaskStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tasks)
}
