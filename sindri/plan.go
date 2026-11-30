package sindri

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// When a goal's plan and code phases resolve to different models, a part
// starts with a planning agent on the plan model: it reads the repository
// and writes a plan, and changes nothing else. When it finishes, the code
// agent starts on the code model, in its own worktree, and follows the plan.
// When both resolve to the same model there is one agent, as before.

// PlanningPrompt is what a planning agent is told.
const PlanningPrompt = "You are the planning agent for this task: another agent, on another model, writes the code afterwards. " +
	"Read the repository and write a plan to {plan}: the files to change and how, the tests to add, and what could go wrong. " +
	"Write nothing else and change no other file; do not write any code. " +
	"Do not write \"Needs a part in\" lines: the coding agent does. Finish with a short summary of the plan."

var errHandOverLater = errors.New("the code agent has no room yet")

// planPath is where a part's plan is written; {worktrees} is filled in when the agent starts.
func planPath(name, project string) string {
	return "{worktrees}/.plans/" + PartsSlug(name) + "-" + project + ".plan.md"
}

// planRequest turns a part's code start into the planning agent that goes
// first, with the code start as its hand-over.
func (w *Work) planRequest(request CodeRequest, project string, code StartRequest) StartRequest {
	path := planPath(request.Name, project)
	_ = os.MkdirAll(filepath.Join(w.Agents.worktreesRoot(), ".plans"), 0o755)
	code.Prompt += "\n\nA planning agent has read the repository and written a plan for this at " + path +
		". Read it first and follow it; where it is wrong or missing, use your own judgment and say so."
	code.AllowedTools = append(code.AllowedTools, "Read(/"+strings.TrimPrefix(path, "/")+")")
	handoff, _ := json.Marshal(code)
	rules := Rules(request.Communication, request.Mode)
	system := strings.ReplaceAll(PlanningPrompt, "{plan}", path)
	if rules != "" {
		system += "\n\n" + rules
	}
	return StartRequest{
		Cwd: project, Prompt: request.Prompt, Label: project + ": plan " + request.Name, Model: request.PlanModel,
		PermissionMode: "auto", AllowedTools: append(append([]string{}, AskAllowed...), "Read(/"+strings.TrimPrefix(path, "/")+")", "Write(/"+strings.TrimPrefix(path, "/")+")", "Edit(/"+strings.TrimPrefix(path, "/")+")"),
		AppendSystemPrompt: system, Session: request.Session, Engine: request.Engine, NoRemote: true, Handoff: string(handoff),
	}
}

// SaveHandoff keeps a planning agent's code agent until it finishes.
func (s *Store) SaveHandoff(agent, request string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO plan_handoffs (agent, request) VALUES (?, ?)`, agent, request)
	return err
}

// handOver starts the code agent of a planning agent that finished, once.
// It returns errHandOverLater when there is no room for it yet; nil for an
// agent that plans nothing, or when the code agent started.
func (w *Work) handOver(a *Agent) error {
	var raw string
	if w.Store.db.QueryRow(`SELECT request FROM plan_handoffs WHERE agent = ?`, a.ID).Scan(&raw) != nil {
		return nil
	}
	var start StartRequest
	if json.Unmarshal([]byte(raw), &start) != nil {
		_, _ = w.Store.db.Exec(`DELETE FROM plan_handoffs WHERE agent = ?`, a.ID)
		return nil
	}
	task, _ := w.Store.TaskOfAgent(a.ID)
	if task == nil {
		return nil
	}
	binding := &Binding{}
	if b, _ := w.Store.BindingOf(a.ID); b != nil {
		binding = b
	}
	code, err := w.start(start, binding.Communication, binding.Mode)
	if err != nil {
		var refused *HTTPError
		if errors.As(err, &refused) && refused.Status == 429 {
			return errHandOverLater
		}
		w.logf("plan: could not start the code agent after planning agent %s: %v", a.ID, err)
		_ = w.Store.EndTask(a.ID, "failed", "The plan is written, but the code agent could not start: "+err.Error())
		_, _ = w.Store.db.Exec(`DELETE FROM plan_handoffs WHERE agent = ?`, a.ID)
		return nil
	}
	_, _ = w.Store.db.Exec(`DELETE FROM plan_handoffs WHERE agent = ?`, a.ID)
	branch := ""
	if code.Worktree != nil {
		branch = code.Worktree.Branch
	}
	if _, err := w.Store.AddTask(task.Session, task.Goal, "code", code.ID, nullString(task.Project, ""), branch, nullInt(task.PartOf), task.GoalID); err != nil {
		w.logf("could not record a task: %v", err)
	}
	w.logf("plan: planning agent %s finished; code agent %s started on %s", a.ID, code.ID, cmpModel(start.Model))
	return nil
}

func nullInt(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}
