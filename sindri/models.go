package sindri

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// Which model a goal's agents run on is decided per phase (plan, code,
// default), by the first rule that matches:
//
//  1. models.<phase> of the goal, then models.default
//  2. autoModel: plan gets Opus, code and everything else Sonnet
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

// What autoModel picks per phase: Opus plans, Sonnet codes and does the rest.
const (
	AutoPlanModel  = "opus"
	AutoCodeModel  = "sonnet"
	AutoOtherModel = "sonnet"
)

// autoModelOf is what autoModel picks for a phase.
func autoModelOf(phase string) string {
	switch phase {
	case PhasePlan:
		return AutoPlanModel
	case PhaseCode:
		return AutoCodeModel
	}
	return AutoOtherModel
}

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
	// Agents is the agent each repo's part ran this phase on, once started; a phase that shares one agent with another lists the same agent.
	Agents []PhaseAgent `json:"agents"`
}

// PhaseAgent is the agent that ran a phase for one repo.
type PhaseAgent struct {
	Repo  string `json:"repo"`
	Agent string `json:"agent"`
}

// ResolveModel picks the model for a phase of a goal.
func ResolveModel(models GoalModels, auto bool, phase, fallback string) ResolvedModel {
	if name := models.Of(phase); name != "" {
		return ResolvedModel{Model: name, Rule: "models." + phase}
	}
	if models.Default != "" {
		return ResolvedModel{Model: models.Default, Rule: "models.default"}
	}
	if auto {
		return ResolvedModel{Model: autoModelOf(phase), Rule: RuleAuto}
	}
	return ResolvedModel{Model: fallback, Rule: RuleFallback}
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

// checkModel is the model a goal's checking agent runs on: the default phase.
func (w *Work) checkModel(goal *Goal) string {
	return w.goalModel(goal, PhaseDefault)
}

// phaseAgents says which agent ran each phase, per repo, from the goal's
// tasks: a repo with a planning agent plans on it and codes on the one that
// followed; one without plans and codes on its one agent. The default phase
// (checks) has the goal's checking agent, if any.
func phaseAgents(resolved map[string]ResolvedModel, tasks []GoalTask, check *GoalCheck) {
	plan, code := map[string]string{}, map[string]string{}
	var repos []string
	for _, t := range currentOrAll(tasks) {
		repo := repoOf(t)
		if t.Agent == "" || repo == "" {
			continue
		}
		if !slices.Contains(repos, repo) {
			repos = append(repos, repo)
		}
		if t.Kind == PhasePlan {
			plan[repo], code[repo] = t.Agent, "" // a new cycle of the part
		} else {
			code[repo] = t.Agent
		}
	}
	p, c, d := resolved[PhasePlan], resolved[PhaseCode], resolved[PhaseDefault]
	p.Agents, c.Agents, d.Agents = []PhaseAgent{}, []PhaseAgent{}, []PhaseAgent{}
	for _, repo := range repos {
		if code[repo] != "" {
			c.Agents = append(c.Agents, PhaseAgent{repo, code[repo]})
		}
		if agent := cmp.Or(plan[repo], code[repo]); agent != "" {
			p.Agents = append(p.Agents, PhaseAgent{repo, agent})
		}
	}
	if check != nil && check.Agent != "" {
		d.Agents = append(d.Agents, PhaseAgent{"", check.Agent})
	}
	resolved[PhasePlan], resolved[PhaseCode], resolved[PhaseDefault] = p, c, d
}

// currentOrAll is every task, oldest first: later ones of a repo replace earlier in phaseAgents.
func currentOrAll(tasks []GoalTask) []GoalTask {
	out := slices.Clone(tasks)
	slices.SortFunc(out, func(a, b GoalTask) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// ModelChoices is what GET /v1/models says: the aliases a goal can pick, what
// autoModel gives, and the model when no rule matches ("" is the CLI default).
type ModelChoices struct {
	Aliases  []string   `json:"aliases"`
	Auto     AutoModels `json:"auto"`
	Fallback string     `json:"fallback"`
}

// AutoModels is what autoModel gives each phase. Work (the plan model) and
// Other (the default model) are kept for older clients only.
type AutoModels struct {
	Plan    string `json:"plan"`
	Code    string `json:"code"`
	Default string `json:"default"`
	Work    string `json:"work"`
	Other   string `json:"other"`
}

// modelChoices is built from the same names ResolveModel uses.
func (w *Work) modelChoices() ModelChoices {
	return ModelChoices{
		Aliases: slices.Clone(ModelAliases),
		Auto: AutoModels{
			Plan: AutoPlanModel, Code: AutoCodeModel, Default: AutoOtherModel,
			Work: AutoPlanModel, Other: AutoOtherModel,
		},
		Fallback: w.Model,
	}
}
