package subagent

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/wickedev/carrier/internal/tool"
)

// depthKey is the context key under which sub-agent recursion depth is carried.
type depthKey struct{}

// WithDepth returns a context carrying recursion depth d. The task tool reads
// this to enforce MaxDepth and passes depth+1 down to each child, so nested
// task calls accumulate depth across the session tree.
func WithDepth(ctx context.Context, d int) context.Context {
	return context.WithValue(ctx, depthKey{}, d)
}

// depthFrom returns the recursion depth carried in ctx, or 0 if unset.
func depthFrom(ctx context.Context) int {
	if d, ok := ctx.Value(depthKey{}).(int); ok {
		return d
	}
	return 0
}

// taskTool is the model-facing "task" tool: it delegates a prompt to a child
// sub-agent via the Spawner and returns the child's summarized result.
//
// It is marked concurrency-safe so multiple task calls in a single turn fan out
// in parallel; the actual fan-out is bounded by the Spawner's semaphore, not by
// the dispatcher's parallelism.
type taskTool struct {
	tool.Base
	spawner *Spawner
	jobs    *JobRegistry
}

// NewTaskTool builds the "task" sub-agent tool backed by s, with jobs handling
// the background path. Any named agents registered on the Spawner are advertised
// in the tool description and accepted via the optional "agent" parameter.
func NewTaskTool(s *Spawner, jobs *JobRegistry) tool.Tool {
	desc := "Delegate a focused unit of work to a sub-agent. The sub-agent runs the full agent loop on the given prompt and returns a summarized result. Use for independent work that can run in parallel. Set background:true to run it detached and poll with task_status / task_output instead of blocking."
	if agents := s.Agents(); len(agents) > 0 {
		sort.Slice(agents, func(i, j int) bool { return agents[i].Name < agents[j].Name })
		var b strings.Builder
		b.WriteString(desc)
		b.WriteString("\n\nAvailable named agents (pass via \"agent\"):")
		for _, a := range agents {
			fmt.Fprintf(&b, "\n- %s: %s", a.Name, a.Description)
		}
		desc = b.String()
	}
	return &taskTool{
		Base: tool.Base{
			ToolName:        "task",
			ToolDescription: desc,
			ToolSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt": map[string]any{
						"type":        "string",
						"description": "The task for the sub-agent to carry out.",
					},
					"description": map[string]any{
						"type":        "string",
						"description": "A short (3-5 word) label for the task.",
					},
					"agent": map[string]any{
						"type":        "string",
						"description": "Optional name of a registered sub-agent to dispatch to (see the list above). Omit for the default general-purpose sub-agent.",
					},
					"background": map[string]any{
						"type":        "boolean",
						"description": "Run the sub-agent detached and return a task id immediately. Poll it with task_status and drain its output with task_output. Defaults to false (blocking).",
					},
				},
				"required": []any{"prompt"},
			},
			// Read-only is unknown (the child may write); leave false. Mark
			// concurrency-safe so a turn's task calls fan out in parallel.
			ConcurrencySafe: true,
			Expose:          tool.Direct,
		},
		spawner: s,
		jobs:    jobs,
	}
}

// Exec spawns a child sub-agent for the prompt. With background:false (default)
// it blocks and returns the child's summary; with background:true it starts a
// detached job and returns the job id. Depth is read from ctx (WithDepth) and
// incremented for the child, so nested task tools respect MaxDepth.
func (t *taskTool) Exec(ctx context.Context, input map[string]any, _ tool.ExecContext) (tool.Result, error) {
	prompt, _ := input["prompt"].(string)
	if prompt == "" {
		return tool.Result{Content: "error: task requires a non-empty prompt", IsError: true}, nil
	}

	agentName, _ := input["agent"].(string)
	depth := depthFrom(ctx)
	parentID := fmt.Sprintf("task.d%d", depth)

	if bg, _ := input["background"].(bool); bg {
		if t.jobs == nil {
			return tool.Result{Content: "error: background tasks are not available in this context", IsError: true}, nil
		}
		desc, _ := input["description"].(string)
		id, err := t.jobs.Start(parentID, agentName, prompt, desc, depth)
		if err != nil {
			return tool.Result{Content: fmt.Sprintf("error: %v", err), IsError: true}, nil
		}
		return tool.Result{Content: fmt.Sprintf("Started background task %s. Poll with task_status / task_output; stop with task_kill.", id)}, nil
	}

	// Children run at depth+1, and their own context carries that depth so any
	// task tool they call in turn keeps accumulating toward MaxDepth.
	childCtx := WithDepth(ctx, depth+1)
	summary, err := t.spawner.SpawnAs(childCtx, parentID, agentName, prompt, depth)
	if err != nil {
		return tool.Result{Content: fmt.Sprintf("error: %v", err), IsError: true}, nil
	}
	return tool.Result{Content: summary}, nil
}

// --- background job polling tools ---------------------------------------------

type taskStatusTool struct {
	tool.Base
	jobs *JobRegistry
}

// NewTaskStatus builds task_status: report a background task's status, or list
// all background tasks when no id is given.
func NewTaskStatus(jobs *JobRegistry) tool.Tool {
	return &taskStatusTool{
		Base: tool.Base{
			ToolName:        "task_status",
			ToolDescription: "Report the status of a background sub-agent task (running/done/error). Omit task_id to list all background tasks.",
			ReadOnly:        true,
			ConcurrencySafe: true,
			Expose:          tool.Direct,
			ToolSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "The background task id (from task with background:true). Omit to list all tasks.",
					},
				},
			},
		},
		jobs: jobs,
	}
}

func (t *taskStatusTool) Exec(_ context.Context, input map[string]any, _ tool.ExecContext) (tool.Result, error) {
	if t.jobs == nil {
		return tool.Result{Content: "error: background tasks are not available in this context", IsError: true}, nil
	}
	id, _ := input["task_id"].(string)
	if id != "" {
		j, ok := t.jobs.Get(id)
		if !ok {
			return tool.Result{Content: fmt.Sprintf("error: no background task with id %q", id), IsError: true}, nil
		}
		return tool.Result{Content: describeJob(j)}, nil
	}
	jobs := t.jobs.List()
	if len(jobs) == 0 {
		return tool.Result{Content: "No background tasks."}, nil
	}
	var b strings.Builder
	for i, j := range jobs {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(describeJob(j))
	}
	return tool.Result{Content: b.String()}, nil
}

// describeJob renders a one-line status summary for a job.
func describeJob(j *Job) string {
	label := j.Description
	if label == "" {
		label = j.Prompt
	}
	if len(label) > 60 {
		label = label[:57] + "..."
	}
	line := fmt.Sprintf("%s [%s] %s", j.ID, j.Status(), label)
	if pending := j.out.Len(); pending > 0 {
		line += fmt.Sprintf(" (%d bytes pending)", pending)
	}
	if err := j.Err(); err != nil {
		line += fmt.Sprintf(" — %v", err)
	}
	return line
}

type taskOutputTool struct {
	tool.Base
	jobs *JobRegistry
}

// NewTaskOutput builds task_output: drain the output a background task has
// produced since the last call (destructive, like bash_output).
func NewTaskOutput(jobs *JobRegistry) tool.Tool {
	return &taskOutputTool{
		Base: tool.Base{
			ToolName:        "task_output",
			ToolDescription: "Return the output a background sub-agent task has produced since the last call to it. Drains the buffer, so each call yields only new text.",
			ConcurrencySafe: true,
			Expose:          tool.Direct,
			ToolSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "The background task id to drain output from.",
					},
				},
				"required": []any{"task_id"},
			},
		},
		jobs: jobs,
	}
}

func (t *taskOutputTool) Exec(_ context.Context, input map[string]any, _ tool.ExecContext) (tool.Result, error) {
	if t.jobs == nil {
		return tool.Result{Content: "error: background tasks are not available in this context", IsError: true}, nil
	}
	id, _ := input["task_id"].(string)
	if id == "" {
		return tool.Result{Content: "error: task_output requires task_id", IsError: true}, nil
	}
	j, ok := t.jobs.Get(id)
	if !ok {
		return tool.Result{Content: fmt.Sprintf("error: no background task with id %q", id), IsError: true}, nil
	}
	out := j.out.Drain()
	if out == "" {
		return tool.Result{Content: fmt.Sprintf("(no new output; task %s is %s)", id, j.Status())}, nil
	}
	return tool.Result{Content: out}, nil
}

type taskKillTool struct {
	tool.Base
	jobs *JobRegistry
}

// NewTaskKill builds task_kill: stop a running background task.
func NewTaskKill(jobs *JobRegistry) tool.Tool {
	return &taskKillTool{
		Base: tool.Base{
			ToolName:        "task_kill",
			ToolDescription: "Stop a running background sub-agent task.",
			Expose:          tool.Direct,
			ToolSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "The background task id to stop.",
					},
				},
				"required": []any{"task_id"},
			},
		},
		jobs: jobs,
	}
}

func (t *taskKillTool) Exec(_ context.Context, input map[string]any, _ tool.ExecContext) (tool.Result, error) {
	if t.jobs == nil {
		return tool.Result{Content: "error: background tasks are not available in this context", IsError: true}, nil
	}
	id, _ := input["task_id"].(string)
	if id == "" {
		return tool.Result{Content: "error: task_kill requires task_id", IsError: true}, nil
	}
	if !t.jobs.Kill(id) {
		return tool.Result{Content: fmt.Sprintf("error: no background task with id %q", id), IsError: true}, nil
	}
	return tool.Result{Content: fmt.Sprintf("Stopped background task %s.", id)}, nil
}
