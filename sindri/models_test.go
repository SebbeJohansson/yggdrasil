package sindri

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestResolveModel(t *testing.T) {
	for _, c := range []struct {
		name       string
		models     GoalModels
		auto       bool
		phase      string
		want, rule string
	}{
		{"explicit phase", GoalModels{Plan: "opus", Default: "haiku"}, false, PhasePlan, "opus", "models.plan"},
		{"default when the phase is not set", GoalModels{Plan: "opus", Default: "haiku"}, false, PhaseCode, "haiku", "models.default"},
		{"explicit beats auto", GoalModels{Code: "sonnet"}, true, PhaseCode, "sonnet", "models.code"},
		{"default beats auto", GoalModels{Default: "haiku"}, true, PhaseCode, "haiku", "models.default"},
		{"auto code is sonnet", GoalModels{}, true, PhaseCode, "sonnet", RuleAuto},
		{"auto plan is opus", GoalModels{}, true, PhasePlan, "opus", RuleAuto},
		{"auto other is sonnet", GoalModels{}, true, PhaseDefault, "sonnet", RuleAuto},
		{"fallback", GoalModels{}, false, PhaseCode, "sonnet", RuleFallback},
	} {
		got := ResolveModel(c.models, c.auto, c.phase, "sonnet")
		if got.Model != c.want || got.Rule != c.rule {
			t.Errorf("%s: got %+v, want %s by %s", c.name, got, c.want, c.rule)
		}
	}
}

func TestValidModel(t *testing.T) {
	for name, ok := range map[string]bool{"opus": true, "sonnet": true, "claude-opus-5-5": true, "claude-sonnet-4-5[1m]": true,
		"gpt-4": false, "": false, "Opus": false, "claude-": false, "opus; rm": false} {
		if ValidModel(name) != ok {
			t.Errorf("ValidModel(%q) = %v, want %v", name, !ok, ok)
		}
	}
	if err := (GoalModels{Code: "gpt-4"}).Check(); err == nil {
		t.Error("an unknown model was accepted")
	}
	if err := (GoalModels{Code: "opus", Plan: "claude-opus-5-5"}).Check(); err != nil {
		t.Error(err)
	}
}

func TestGoalModelsStored(t *testing.T) {
	w, _ := newWork(t)
	goal, _ := w.Store.AddGoal("g", nil, "manual", "", "s")
	on := true
	if err := w.Store.SetGoalModels(goal.ID, &GoalModels{Code: "opus"}, &on); err != nil {
		t.Fatal(err)
	}
	got, _ := w.Store.Goal(goal.ID)
	if got.Models.Code != "opus" || !got.AutoModel {
		t.Errorf("stored %+v auto %v", got.Models, got.AutoModel)
	}
}

func TestAGoalsAgentRunsOnItsResolvedModel(t *testing.T) {
	w, _ := newWork(t)
	goal, _ := w.Store.AddGoal("Add a work file", []string{"demo"}, "manual", "", "goal-m")
	logged := ""
	w.logf = func(format string, args ...any) { logged += fmt.Sprintf(format, args...) + "\n" }
	auto := true
	_ = w.Store.SetGoalModels(goal.ID, &GoalModels{Code: "claude-opus-5-5"}, &auto)
	started, _, err := w.StartGoal(goal.ID, nil)
	if err != nil || len(started) != 1 {
		t.Fatalf("got %+v %v", started, err)
	}
	waitFor(t, w.Agents, started[0].AgentID, func(a *Agent) bool { return a.Status == Waiting })
	if !strings.Contains(logged, "on claude-opus-5-5, rule models.code") {
		t.Errorf("logged %q", logged)
	}
	if got := w.codeRequest(CodeRequest{Model: "opus", Projects: []string{"demo"}}, "demo", "", nil, "").Model; got != "opus" {
		t.Errorf("request model %q", got)
	}
	view := must2(w.goalView(goal.ID))
	if view.Resolved[PhaseCode].Rule != "models.code" || view.Resolved[PhaseDefault].Model != "sonnet" {
		t.Errorf("resolved %+v", view.Resolved)
	}
}

func TestADifferentPlanModelStartsAPlanningAgentThenTheCodeAgent(t *testing.T) {
	w, _ := newWork(t)
	goal, _ := w.Store.AddGoal("Build the whole thing", []string{"demo"}, "manual", "", "goal-p")
	_ = w.Store.SetGoalModels(goal.ID, &GoalModels{Plan: "opus", Code: "sonnet"}, nil)
	started, _, err := w.StartGoal(goal.ID, nil)
	if err != nil || len(started) != 1 {
		t.Fatalf("got %+v %v", started, err)
	}
	planner := started[0].AgentID
	if started[0].Phase != PhasePlan {
		t.Fatalf("phase %q", started[0].Phase)
	}
	if a, _ := w.Agents.Get(planner); a.Worktree != nil {
		t.Error("the planning agent made a worktree")
	}
	if view := must2(w.goalView(goal.ID)); view.State != "running" || view.Tasks[0].Kind != PhasePlan {
		t.Errorf("state %s tasks %+v", view.State, view.Tasks)
	}
	waitFor(t, w.Agents, planner, func(a *Agent) bool { return a.Status == Waiting })
	feedUntil(t, w, func() bool {
		view := must2(w.goalView(goal.ID))
		return len(view.Tasks) == 2
	})
	view := must2(w.goalView(goal.ID))
	coder := view.Tasks[1]
	if coder.Kind != "code" || coder.Agent == planner || coder.Branch == nil {
		t.Fatalf("code task %+v", coder)
	}
	if view.Resolved[PhasePlan].Agents[0].Agent != planner || view.Resolved[PhaseCode].Agents[0].Agent != coder.Agent {
		t.Errorf("agents %+v", view.Resolved)
	}
	if n := len(must2(w.Store.GoalTasks())); n != 2 {
		t.Errorf("%d tasks: the hand-over ran twice", n)
	}
}

func TestTheSamePlanAndCodeModelShareOneAgent(t *testing.T) {
	w, _ := newWork(t)
	goal, _ := w.Store.AddGoal("Add a work file", []string{"demo"}, "manual", "", "goal-s")
	_ = w.Store.SetGoalModels(goal.ID, &GoalModels{Plan: "opus", Code: "opus"}, nil)
	started, _, err := w.StartGoal(goal.ID, nil)
	if err != nil || len(started) != 1 || started[0].Phase != "" {
		t.Fatalf("got %+v %v", started, err)
	}
	waitFor(t, w.Agents, started[0].AgentID, func(a *Agent) bool { return a.Status == Waiting })
	view := must2(w.goalView(goal.ID))
	if view.Resolved[PhasePlan].Agents[0].Agent != started[0].AgentID || view.Resolved[PhaseCode].Agents[0].Agent != started[0].AgentID {
		t.Errorf("agents %+v", view.Resolved)
	}
}

func TestModelChoices(t *testing.T) {
	w := &Work{Model: "haiku"}
	got := w.modelChoices()
	if strings.Join(got.Aliases, ",") != "opus,sonnet,haiku,fable" {
		t.Errorf("aliases %v", got.Aliases)
	}
	auto := func(phase string) string { return ResolveModel(GoalModels{}, true, phase, "").Model }
	if got.Auto.Plan != auto(PhasePlan) || got.Auto.Code != auto(PhaseCode) || got.Auto.Default != auto(PhaseDefault) || got.Auto.Work != got.Auto.Plan || got.Auto.Other != got.Auto.Default {
		t.Errorf("auto %+v drifted from ResolveModel", got.Auto)
	}
	if got.Fallback != "haiku" {
		t.Errorf("fallback %q", got.Fallback)
	}
	b, _ := json.Marshal(got)
	if string(b) != `{"aliases":["opus","sonnet","haiku","fable"],"auto":{"plan":"opus","code":"sonnet","default":"sonnet","work":"opus","other":"sonnet"},"fallback":"haiku"}` {
		t.Errorf("json %s", b)
	}
}
