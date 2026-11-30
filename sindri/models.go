package sindri

import (
	"regexp"
	"slices"
	"strings"
)

// Which model a goal's agents run on is decided per phase (plan, code,
// default), by the first rule that matches:
//
//  1. models.<phase> of the goal, then models.default
//  2. autoModel: work agents (plan, code) get Opus, the others Sonnet
//  3. DELEGATE_MODEL
//
// The rule that applied is logged with every agent a goal starts.

// Phases of a goal's work. Plan and code are work; default is every other
// agent of the goal (its checks).
const (
	PhasePlan    = "plan"
	PhaseCode    = "code"
	PhaseDefault = "default"
)

// Rule names say which rule picked a model.
const (
	RuleAuto     = "auto"
	RuleFallback = "fallback"
)

// ModelAliases are the short names the Claude CLI takes.
var ModelAliases = []string{"opus", "sonnet", "haiku", "fable"}

var fullModelID = regexp.MustCompile(`^claude-[a-z0-9][a-z0-9.\-]{0,60}(\[1m\])?$`)

// ValidModel is whether name is an alias or a full model ID.
func ValidModel(name string) bool {
	return slices.Contains(ModelAliases, name) || fullModelID.MatchString(name)
}

// GoalModels is the model a goal chose for each phase; empty is not chosen.
type GoalModels struct {
	Plan    string `json:"plan,omitempty"`
	Code    string `json:"code,omitempty"`
	Default string `json:"default,omitempty"`
}

// Of is the model chosen for a phase, "" when none.
func (m GoalModels) Of(phase string) string {
	switch phase {
	case PhasePlan:
		return m.Plan
	case PhaseCode:
		return m.Code
	}
	return m.Default
}

// Check rejects a name that is neither an alias nor a full model ID.
func (m GoalModels) Check() error {
	for _, phase := range []string{PhasePlan, PhaseCode, PhaseDefault} {
		if name := m.Of(phase); name != "" && !ValidModel(name) {
			return httpErr(400, "`models.%s` must be an alias (%s) or a full model ID such as claude-opus-5-5", phase, strings.Join(ModelAliases, ", "))
		}
	}
	return nil
}

// ResolvedModel is the model a phase runs on and the rule that picked it.
type ResolvedModel struct {
	Model string `json:"model"`
	Rule  string `json:"rule"`
}

// ResolveModel picks the model for a phase of a goal.
func ResolveModel(models GoalModels, auto bool, phase, fallback string) ResolvedModel {
	if name := models.Of(phase); name != "" {
		return ResolvedModel{name, "models." + phase}
	}
	if models.Default != "" {
		return ResolvedModel{models.Default, "models.default"}
	}
	if auto {
		if phase == PhasePlan || phase == PhaseCode {
			return ResolvedModel{"opus", RuleAuto}
		}
		return ResolvedModel{"sonnet", RuleAuto}
	}
	return ResolvedModel{fallback, RuleFallback}
}

// ResolveModels is every phase's model.
func ResolveModels(models GoalModels, auto bool, fallback string) map[string]ResolvedModel {
	out := map[string]ResolvedModel{}
	for _, phase := range []string{PhasePlan, PhaseCode, PhaseDefault} {
		out[phase] = ResolveModel(models, auto, phase, fallback)
	}
	return out
}

// goalModel is the model a goal's agent of a phase starts on, logged with its rule.
func (w *Work) goalModel(goal *Goal, phase string) string {
	if goal == nil {
		return w.Model
	}
	r := ResolveModel(goal.Models, goal.AutoModel, phase, w.Model)
	w.logf("model: goal %d %s agent on %s, rule %s", goal.ID, phase, cmpModel(r.Model), r.Rule)
	return r.Model
}

func cmpModel(name string) string {
	if name == "" {
		return "the CLI default"
	}
	return name
}

// checkModel is the model a goal's checking agent runs on: only a choice of
// the goal's, never the fallback, which checks never had.
func (w *Work) checkModel(goal *Goal) string {
	if goal == nil {
		return ""
	}
	if r := ResolveModel(goal.Models, goal.AutoModel, PhaseDefault, ""); r.Rule != RuleFallback {
		w.logf("model: goal %d check agent on %s, rule %s", goal.ID, r.Model, r.Rule)
		return r.Model
	}
	return ""
}
