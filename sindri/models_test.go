package sindri

import (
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
		{"auto work is opus", GoalModels{}, true, PhaseCode, "opus", RuleAuto},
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
