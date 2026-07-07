package subagent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
)

// This file adds background ("fire-and-poll") sub-agents, mirroring the
// background-shell model (bash run_in_background + bash_output + kill_shell):
// task(background:true) starts a child detached, returns a job ID immediately,
// and the model polls task_status / drains task_output / stops task_kill later.
// Jobs are rooted at the session-scoped context so they outlive the triggering
// turn but never the session.

// job status values.
const (
	jobRunning = "running"
	jobDone    = "done"
	jobError   = "error"
)

// jobBuffer accumulates a child's streamed output and hands it out destructively
// (Drain), so each task_output call returns only text produced since the last —
// the same semantics as a background shell's ReadNew.
type jobBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (j *jobBuffer) Append(s string) {
	j.mu.Lock()
	j.b.WriteString(s)
	j.mu.Unlock()
}

// Drain returns the buffered text and clears it.
func (j *jobBuffer) Drain() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := j.b.String()
	j.b.Reset()
	return s
}

// Len reports the number of buffered (undrained) bytes.
func (j *jobBuffer) Len() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.b.Len()
}

// Job is one background sub-agent run.
type Job struct {
	ID          string
	Prompt      string
	Agent       string
	Description string

	out    *jobBuffer
	status atomic.Value // string: jobRunning | jobDone | jobError
	cancel context.CancelFunc
	done   chan struct{}

	errMu sync.Mutex
	err   error
}

// Status returns the job's current status string.
func (j *Job) Status() string {
	s, _ := j.status.Load().(string)
	return s
}

func (j *Job) setErr(err error) {
	j.errMu.Lock()
	j.err = err
	j.errMu.Unlock()
}

// Err returns the job's terminal error, if any.
func (j *Job) Err() error {
	j.errMu.Lock()
	defer j.errMu.Unlock()
	return j.err
}

// JobRegistry tracks background sub-agent jobs for one session. Its context
// bounds every job's lifetime — cancelled on session end so no background agent
// outlives the session. It is safe for concurrent use.
type JobRegistry struct {
	ctx     context.Context
	spawner *Spawner

	mu   sync.Mutex
	jobs map[string]*Job
	seq  int
}

// NewJobRegistry builds a registry whose jobs run under ctx (typically the
// session-scoped background context) and spawn via s.
func NewJobRegistry(ctx context.Context, s *Spawner) *JobRegistry {
	return &JobRegistry{ctx: ctx, spawner: s, jobs: make(map[string]*Job)}
}

// Start launches a background sub-agent for prompt and returns its job ID. The
// child streams its output into the job's buffer; status flips to done/error
// when it finishes. depth is enforced (MaxDepth) exactly as for a synchronous
// task — Start surfaces that via the returned error.
func (r *JobRegistry) Start(parentID, agentName, prompt, desc string, depth int) (string, error) {
	if depth >= r.spawner.MaxDepth() {
		return "", fmt.Errorf("subagent: recursion depth %d exceeds max %d", depth, r.spawner.MaxDepth())
	}

	r.mu.Lock()
	r.seq++
	id := fmt.Sprintf("task-%d", r.seq)
	jobCtx, cancel := context.WithCancel(r.ctx)
	j := &Job{
		ID:          id,
		Prompt:      prompt,
		Agent:       agentName,
		Description: desc,
		out:         &jobBuffer{},
		cancel:      cancel,
		done:        make(chan struct{}),
	}
	j.status.Store(jobRunning)
	r.jobs[id] = j
	r.mu.Unlock()

	go func() {
		defer close(j.done)
		// Children of a background job run one level deeper, like a sync task.
		childCtx := WithDepth(jobCtx, depth+1)
		err := r.spawner.SpawnInto(childCtx, id, agentName, prompt, depth, j.out.Append)
		if err != nil {
			j.setErr(err)
			j.status.Store(jobError)
			return
		}
		j.status.Store(jobDone)
	}()

	return id, nil
}

// Get returns the job registered under id.
func (r *JobRegistry) Get(id string) (*Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	return j, ok
}

// List returns all jobs in stable ID order.
func (r *JobRegistry) List() []*Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*Job, 0, len(r.jobs))
	for _, j := range r.jobs {
		out = append(out, j)
	}
	// IDs are task-N with monotonic N; sort by seq for stable output.
	for i := 1; i < len(out); i++ {
		for k := i; k > 0 && less(out[k].ID, out[k-1].ID); k-- {
			out[k], out[k-1] = out[k-1], out[k]
		}
	}
	return out
}

// less orders task-N IDs by their numeric suffix.
func less(a, b string) bool {
	var ai, bi int
	fmt.Sscanf(a, "task-%d", &ai)
	fmt.Sscanf(b, "task-%d", &bi)
	return ai < bi
}

// Kill cancels a running job. It returns false if no such job exists.
func (r *JobRegistry) Kill(id string) bool {
	r.mu.Lock()
	j, ok := r.jobs[id]
	r.mu.Unlock()
	if !ok {
		return false
	}
	j.cancel()
	return true
}

// CloseAll cancels every tracked job. Called on session end; the registry's
// context is typically already cancelled, which also unblocks the jobs.
func (r *JobRegistry) CloseAll() {
	r.mu.Lock()
	jobs := make([]*Job, 0, len(r.jobs))
	for _, j := range r.jobs {
		jobs = append(jobs, j)
	}
	r.mu.Unlock()
	for _, j := range jobs {
		j.cancel()
	}
}
