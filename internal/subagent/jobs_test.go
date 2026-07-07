package subagent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wickedev/carrier/internal/tool"
)

func newJobSpawner(t *testing.T, eng *fakeEngine) *Spawner {
	t.Helper()
	return New(SpawnerConfig{
		Engine:        eng,
		Store:         newStore(t),
		Tools:         tool.NewRegistry(),
		MaxConcurrent: 4,
		MaxDepth:      3,
	})
}

// waitDone waits for a job to finish or fails after timeout.
func waitDone(t *testing.T, j *Job, timeout time.Duration) {
	t.Helper()
	select {
	case <-j.done:
	case <-time.After(timeout):
		t.Fatalf("job %s did not finish within %s (status=%s)", j.ID, timeout, j.Status())
	}
}

func TestBackgroundJobLifecycle(t *testing.T) {
	t.Parallel()
	eng := &fakeEngine{text: "child-output"}
	sp := newJobSpawner(t, eng)
	reg := NewJobRegistry(context.Background(), sp)

	id, err := reg.Start("parent", "", "do work", "work", 0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j, ok := reg.Get(id)
	if !ok {
		t.Fatalf("job %s not found", id)
	}

	waitDone(t, j, 5*time.Second)
	if j.Status() != jobDone {
		t.Fatalf("status: got %q want %q", j.Status(), jobDone)
	}

	// Draining the output via the tool yields the child's text, and a second
	// drain is empty (destructive semantics).
	out := NewTaskOutput(reg)
	res, err := out.Exec(context.Background(), map[string]any{"task_id": id}, tool.ExecContext{})
	if err != nil || res.IsError {
		t.Fatalf("task_output: err=%v res=%+v", err, res)
	}
	if res.Content != "child-output" {
		t.Fatalf("output: got %q want %q", res.Content, "child-output")
	}
	res2, _ := out.Exec(context.Background(), map[string]any{"task_id": id}, tool.ExecContext{})
	if res2.IsError || res2.Content == "child-output" {
		t.Fatalf("second drain should be empty, got %+v", res2)
	}
}

func TestTaskStatusToolListsAndReports(t *testing.T) {
	t.Parallel()
	eng := &fakeEngine{text: "ok"}
	sp := newJobSpawner(t, eng)
	reg := NewJobRegistry(context.Background(), sp)

	status := NewTaskStatus(reg)

	// No jobs yet.
	res, _ := status.Exec(context.Background(), map[string]any{}, tool.ExecContext{})
	if res.Content != "No background tasks." {
		t.Fatalf("empty status: %q", res.Content)
	}

	id, err := reg.Start("parent", "", "a prompt", "label", 0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j, _ := reg.Get(id)
	waitDone(t, j, 5*time.Second)

	// Single-job report includes id and status.
	one, _ := status.Exec(context.Background(), map[string]any{"task_id": id}, tool.ExecContext{})
	if one.IsError || one.Content == "" {
		t.Fatalf("single status: %+v", one)
	}

	// Unknown id is an error result.
	bad, _ := status.Exec(context.Background(), map[string]any{"task_id": "task-999"}, tool.ExecContext{})
	if !bad.IsError {
		t.Fatalf("expected error for unknown id, got %+v", bad)
	}
}

func TestTaskKillStopsRunningJob(t *testing.T) {
	t.Parallel()
	// A slow child stays running long enough to be killed.
	eng := &fakeEngine{text: "slow", delay: 3 * time.Second}
	sp := newJobSpawner(t, eng)
	reg := NewJobRegistry(context.Background(), sp)

	id, err := reg.Start("parent", "", "long task", "", 0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j, _ := reg.Get(id)
	if j.Status() != jobRunning {
		t.Fatalf("expected running, got %q", j.Status())
	}

	if !reg.Kill(id) {
		t.Fatalf("Kill returned false")
	}
	waitDone(t, j, 5*time.Second) // cancel must unblock the child promptly

	if reg.Kill("task-999") {
		t.Fatalf("Kill of unknown id should be false")
	}
}

func TestStartEnforcesMaxDepth(t *testing.T) {
	t.Parallel()
	eng := &fakeEngine{text: "x"}
	sp := newJobSpawner(t, eng) // MaxDepth 3
	reg := NewJobRegistry(context.Background(), sp)

	if _, err := reg.Start("parent", "", "deep", "", 3); err == nil {
		t.Fatalf("expected depth error at depth == maxDepth")
	}
}

func TestCloseAllReapsJobs(t *testing.T) {
	t.Parallel()
	eng := &fakeEngine{text: "slow", delay: 3 * time.Second}
	sp := newJobSpawner(t, eng)
	reg := NewJobRegistry(context.Background(), sp)

	id, err := reg.Start("parent", "", "long", "", 0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j, _ := reg.Get(id)

	reg.CloseAll()
	waitDone(t, j, 5*time.Second)
}

func TestTaskToolBackgroundPath(t *testing.T) {
	t.Parallel()
	eng := &fakeEngine{text: "bg-done"}
	sp := newJobSpawner(t, eng)
	reg := NewJobRegistry(context.Background(), sp)

	task := NewTaskTool(sp, reg)
	res, err := task.Exec(context.Background(), map[string]any{
		"prompt": "go do it", "background": true, "description": "bg",
	}, tool.ExecContext{})
	if err != nil || res.IsError {
		t.Fatalf("task background: err=%v res=%+v", err, res)
	}
	if !strings.Contains(res.Content, "Started background task") {
		t.Fatalf("unexpected background ack: %q", res.Content)
	}

	// Exactly one job should have been created.
	jobs := reg.List()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}
	waitDone(t, jobs[0], 5*time.Second)
}
