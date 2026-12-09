package sindri

// Handing work to agents, and following them: coding tasks (one agent per
// repo, all on one branch name when a task spans several), question agents,
// follow-ups, the parts one agent asks for, the tool calls allowed on your
// behalf, failed tests sent back once, and every change posted into your
// conversation in Norn. Ported from my-agent's tasks/delegate.ts, parts.ts,
// agentFeed.ts, ledger.ts and followThrough.ts.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"yggdrasil/internal/linear"
	"yggdrasil/internal/tell"
	"yggdrasil/internal/timing"
)

// MaxParts is the most repositories one task spans.
const MaxParts = 4

// scheduledRetry is how long a task waiting for Claude usage waits between tries.
const scheduledRetry = 30 * time.Minute

// CodingAgentSettings say which CLI new agents run on.
type CodingAgentSettings struct {
	Primary string `json:"primary"` // claude or copilot
	// Engines is the CLIs turned on here (COPILOT_BIN=off leaves Copilot
	// out, CLAUDE_BIN=off Claude). Read only: it is never saved.
	Engines []string `json:"engines,omitempty"`
}

// AutomationSettings say what Sindri does on its own.
type AutomationSettings struct {
	AutoAllow     bool `json:"autoAllow"`
	FollowThrough bool `json:"followThrough"`
}

// NornClient posts what agents say into your conversations in Norn.
type NornClient struct {
	URL, Token string
	HTTP       *http.Client
}

// Post adds a message to a conversation: an agent's when agent is set, else Sindri's own.
func (c *NornClient) Post(ctx context.Context, session, agent, label, content string) error {
	if c == nil || c.URL == "" {
		return errors.New("norn is not set up")
	}
	body, _ := json.Marshal(map[string]string{"agent": agent, "label": label, "content": content})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URL, "/")+"/v1/conversations/"+url.PathEscape(session)+"/agent-turns", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.Token)
	timing.Pass(ctx, request)
	timer := timing.Begin(ctx, "post to norn")
	response, err := c.HTTP.Do(request)
	if err != nil {
		timer.End(err, "")
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		text, _ := io.ReadAll(io.LimitReader(response.Body, 300))
		err := fmt.Errorf("norn answered %d: %s", response.StatusCode, strings.TrimSpace(string(text)))
		timer.End(err, "")
		return err
	}
	timer.End(nil, clipped(content, 80))
	return nil
}

// Work hands work to agents and follows them.
type Work struct {
	Agents *Manager
	Store  *Store
	Norn   *NornClient
	// Model is the model coding and question agents run on; empty is the CLI's default.
	Model string
	// AskCwd is where question agents run.
	AskCwd string
	// Transcripts is where your Claude Code transcripts are, which question agents may read without asking.
	Transcripts string
	// AutoAllowDefault is automation.autoAllow before it is set.
	AutoAllowDefault bool
	logf             func(string, ...any)
	// Linear lists issues as goal candidates and moves them as goals move; off without LINEAR_KEY.
	Linear       *linear.Client
	linearFailed map[int64]time.Time
	// Hermodr reaches you through Hermóðr: the night shift's morning report.
	Hermodr tell.Teller
	// Zone is the time zone the night shift's times are in.
	Zone *time.Location
	// Repair is where self-repair reads Gjallar's alerts and Norn's decisions; nil turns it off.
	Repair *Repair
	// Kinds judges a goal's kind for races; nil guesses from keywords alone.
	Kinds KindJudge
	// Why asks Norn why a goal exists, for its agents' prompts (why.go); nil never asks.
	Why WhyAsker
	// complete is one model answer, for follow-through's goal check; nil is Agents.Complete.
	complete func(context.Context, CompleteRequest) (CompleteAnswer, error)
	feeding  sync.Mutex
	// Hub is GitHub for shipping (ship.go); nil is the GitHub CLI.
	Hub shipHub
	// Native runs Claude's own /ship in a herdr pane; nil is herdr.
	Native     shipNative
	shipping   sync.Mutex
	noShipKick bool // tests tick shipping themselves
	verifying  sync.Mutex
	// startChecker starts a goal's checking agent (verify.go); nil is Agents.Start.
	startChecker func(StartRequest) (*Agent, error)
}

// CodingAgent is the CLI new agents run on.
func (w *Work) CodingAgent() CodingAgentSettings {
	settings := CodingAgentSettings{Primary: "claude"}
	w.Store.Setting("coding-agent", &settings)
	settings.Engines = w.Agents.EnginesOn()
	if !slices.Contains(settings.Engines, settings.Primary) {
		// The saved one is turned off: the first that is on, else Claude (which then refuses).
		settings.Primary = "claude"
		if len(settings.Engines) > 0 {
			settings.Primary = settings.Engines[0]
		}
	}
	return settings
}

// Automation is what Sindri does on its own.
func (w *Work) Automation() AutomationSettings {
	settings := AutomationSettings{AutoAllow: w.AutoAllowDefault, FollowThrough: true}
	w.Store.Setting("automation", &settings)
	return settings
}

func (w *Work) start(request StartRequest, communication, mode string) (*Agent, error) {
	if primary := w.CodingAgent().Primary; request.Engine == "" && !request.NoTools && primary != "claude" {
		request.Engine = primary
	}
	a, err := w.Agents.Start(request)
	if err != nil {
		return nil, err
	}
	if request.Session != "" {
		_ = w.Store.Bind(a.ID, request.Session, communication, mode, signatureOf(a))
	}
	if request.Handoff != "" {
		if err := w.Store.SaveHandoff(a.ID, request.Handoff); err != nil {
			w.logf("could not keep a planning agent's hand-over: %v", err)
		}
	}
	return a, nil
}

// --- coding tasks ------------------------------------------------------------------

// CodeRequest is POST /v1/work/code: the hand-over Norn built, and where.
type CodeRequest struct {
	Session string `json:"session"`
	// Prompt is the task with its background, as Norn wrote it.
	Prompt string `json:"prompt"`
	// Name is the task in a few words, for labels and the branch.
	Name          string   `json:"name"`
	Projects      []string `json:"projects"`
	Communication string   `json:"communication,omitempty"`
	Mode          string   `json:"mode,omitempty"`
	GoalID        *int64   `json:"goalId,omitempty"`
	// Goal is what the ledger calls the task, in your words; Name when empty.
	Goal string `json:"goal,omitempty"`
	// Engine is the agent engine to run on (claude, copilot, opencode); empty is the coding-agent setting.
	Engine string `json:"engine,omitempty"`
	// Model is the model to run on; empty is Work's Model.
	Model string `json:"model,omitempty"`
	// PlanModel is the model of a planning agent that goes first; only with PlanSeparate (plan.go).
	PlanModel    string `json:"planModel,omitempty"`
	PlanSeparate bool   `json:"planSeparate,omitempty"`
}

// Started is one agent a request started.
type Started struct {
	AgentID string `json:"agentId"`
	Status  string `json:"status"`
	Project string `json:"project,omitempty"`
	Branch  string `json:"branch,omitempty"`
	// Phase is plan for a planning agent, whose code agent starts when it finishes; empty for one that codes.
	Phase string `json:"phase,omitempty"`
}

// Handed is what handing work over did.
type Handed struct {
	Answer  string    `json:"answer"`
	Parts   []Started `json:"parts"`
	Busy    []string  `json:"busy"`
	Failed  []string  `json:"failed"`
	partOf  int64
	goalID  *int64
	pending []StartRequest
}

type joining struct {
	slug     string
	projects []string
}

func (w *Work) codeRequest(request CodeRequest, project string, slug string, others []string, lead string) StartRequest {
	system := CodingPrompt
	if names := projectNames(FindProjects(w.Agents.roots[0])); len(names) > 0 {
		system += "\n\nTheir repositories, by the name to use in \"Needs a part in <repo>\": " + strings.Join(names, ", ") + "."
	}
	if len(others) > 0 {
		system += "\n\n" + PartsPrompt(slug, project, others, lead)
	}
	if rules := Rules(request.Communication, request.Mode); rules != "" {
		system += "\n\n" + rules
	}
	return StartRequest{
		Cwd: project, Prompt: request.Prompt, Label: project + ": " + request.Name, Model: cmp.Or(request.Model, w.Model), Worktree: true,
		PermissionMode: "auto", AllowedTools: append(append([]string{}, CodingAllowed...), append(PlanRules(slug), "Write(/{shots}/**)", "Read(/{shots}/**)")...),
		DisallowedTools: CodingDenied, AppendSystemPrompt: system, Slug: slug, Session: request.Session, Engine: request.Engine,
	}
}

// Code starts one coding agent per project, all on one branch name when
// there are several. A project the host has no room for waits, and starts
// when an agent finishes.
func (w *Work) Code(request CodeRequest, join *joining) Handed {
	projects := slices.Compact(slices.Clone(request.Projects))
	several := len(projects) > 1 || join != nil
	slug, lead, all := "", "", projects
	if several {
		slug, lead = PartsSlug(request.Name), projects[0]
		if join != nil {
			slug, lead = join.slug, ""
			all = slices.Compact(append(slices.Clone(join.projects), projects...))
		}
	}
	handed := Handed{Parts: []Started{}, Busy: []string{}, Failed: []string{}, goalID: request.GoalID}
	for _, project := range projects {
		var others []string
		for _, other := range all {
			if other != project {
				others = append(others, other)
			}
		}
		start := w.codeRequest(request, project, slug, others, lead)
		if request.PlanSeparate {
			start = w.planRequest(request, project, start)
		}
		a, err := w.start(start, request.Communication, request.Mode)
		if err != nil {
			var refused *HTTPError
			if errors.As(err, &refused) && refused.Status == 429 {
				handed.Busy = append(handed.Busy, project)
				handed.pending = append(handed.pending, start)
			}
			handed.Failed = append(handed.Failed, fmt.Sprintf("Could not start a coding agent in %s: %v", project, err))
			continue
		}
		started := Started{AgentID: a.ID, Status: a.Status, Project: project}
		if start.Handoff != "" {
			started.Phase = PhasePlan
		}
		if a.Worktree != nil {
			started.Branch = a.Worktree.Branch
		}
		handed.Parts = append(handed.Parts, started)
	}
	if len(handed.Parts) == 0 {
		handed.Answer = strings.Join(handed.Failed, "\n")
		return handed
	}
	branch := handed.Parts[0].Branch
	if branch == "" {
		branch = "agent/" + slug
	}
	var names []string
	for _, part := range handed.Parts {
		names = append(names, part.Project)
	}
	switch {
	case !several:
		on := ""
		if handed.Parts[0].Branch != "" {
			on = " on branch " + handed.Parts[0].Branch
		}
		handed.Answer = fmt.Sprintf("Claude is coding this in %s%s. Your own checkout is untouched; the summary will appear here.", handed.Parts[0].Project, on)
	case join != nil:
		handed.Answer = fmt.Sprintf("Started the %s part%s on %s, beside %s. Your own checkouts are untouched.", strings.Join(names, " and "), plural(len(names)), branch, strings.Join(join.projects, " and "))
	default:
		handed.Answer = fmt.Sprintf("Claude is coding this in %d parts, one agent each: %s, all on %s. Your own checkouts are untouched; each summary will appear here.", len(names), strings.Join(names, ", "), branch)
	}
	if len(handed.Failed) > 0 {
		handed.Answer += "\n" + strings.Join(handed.Failed, "\n")
	}
	return handed
}

// record writes what was handed over into the ledger: one task, or one per
// part, and a waiting task for each project that had no room.
func (w *Work) record(session, goal string, handed *Handed) {
	several := len(handed.Parts) > 1 || handed.partOf != 0
	group := handed.partOf
	for _, part := range handed.Parts {
		partOf := int64(0)
		if several {
			partOf = group
			if partOf == 0 {
				partOf = -1
			}
		}
		kind := "code"
		if part.Phase == PhasePlan {
			kind = PhasePlan
		}
		id, err := w.Store.AddTask(session, goal, kind, part.AgentID, part.Project, part.Branch, partOf, handed.goalID)
		if err != nil {
			w.logf("could not record a task: %v", err)
			continue
		}
		if several && group == 0 {
			group = id
		}
	}
	for _, start := range handed.pending {
		if group == 0 && len(handed.Parts) > 0 {
			group = -1
		}
		kind := "code"
		if start.Handoff != "" {
			kind = PhasePlan
		}
		id, err := w.Store.AddTask(session, goal, kind, "", start.Cwd, "", group, handed.goalID)
		if err != nil {
			continue
		}
		// It starts when an agent finishes: the next feed pass after that.
		waiting := Scheduled{Prompt: mustJSON(start), NextTryAt: w.Store.ms()}
		_, _ = w.Store.db.Exec(`UPDATE tasks SET outcome = 'scheduled', result = 'Waiting for room for another agent.', scheduled = ? WHERE id = ?`, mustJSON(waiting), id)
	}
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

// --- questions, follow-ups ---------------------------------------------------------

// AskRequest is POST /v1/work/ask: a question that needs tools.
type AskRequest struct {
	Session       string `json:"session"`
	Prompt        string `json:"prompt"`
	Name          string `json:"name"`
	Communication string `json:"communication,omitempty"`
	Mode          string `json:"mode,omitempty"`
	// Agent is the conversation's question agent, followed up when it is settled.
	Agent string `json:"agent,omitempty"`
	// FollowUp is what the agent is sent when it is followed up instead of started.
	FollowUp string `json:"followUp,omitempty"`
	Goal     string `json:"goal,omitempty"`
	// NoTools starts the agent with no tools and no MCP servers: it answers
	// from the prompt alone (a meeting brief Norn gathered itself).
	NoTools bool `json:"noTools,omitempty"`
}

// AskLabelPrefix starts every question agent's label.
const AskLabelPrefix = "ask: "

// AskPermissionMode is the permission mode a question agent runs in for the
// conversation's mode: auto lets Claude's auto mode decide each tool call
// (git writes still ask you), anything else asks you for whatever is not
// allowed up front.
func AskPermissionMode(mode string) string {
	if mode == "auto" {
		return "auto"
	}
	return "default"
}

func settled(status string) bool {
	return status == Waiting || status == Done || status == Failed || status == Aborted
}

// Ask hands a question to a question agent: the conversation's own when it
// is settled, else a new one, read-only, across every project.
func (w *Work) Ask(request AskRequest) (*Agent, error) {
	rules := Rules(request.Communication, request.Mode)
	if request.Agent != "" {
		if existing, err := w.Agents.Get(request.Agent); err == nil && settled(existing.Status) && exists(existing.Cwd) {
			text := request.FollowUp
			if text == "" {
				text = request.Prompt
			}
			if rules != "" {
				text += "\n\n(Norn: " + rules + ")"
			}
			if err := w.Agents.SetPermissionMode(existing.ID, AskPermissionMode(request.Mode)); err != nil {
				return nil, err
			}
			w.Agents.AskFor(existing.ID, AskAsked)
			a, err := w.Agents.Prompt(existing.ID, text, nil, false)
			if err == nil {
				_ = w.Store.Bind(a.ID, request.Session, request.Communication, request.Mode, "")
				_ = w.Store.ReopenTask(a.ID)
			}
			return a, err
		}
	}
	prompt := request.Prompt
	if rules != "" {
		prompt += "\n\n" + rules
	}
	start := StartRequest{
		Cwd: w.AskCwd, Prompt: prompt, Label: AskLabelPrefix + request.Name, Model: w.Model, AddRoots: true,
		PermissionMode: AskPermissionMode(request.Mode), AllowedTools: w.askAllowed(), AskTools: AskAsked, Session: request.Session,
		NoRemote: true,
	}
	if request.NoTools {
		start.AddRoots, start.AllowedTools, start.AskTools, start.NoTools = false, nil, nil, true
	}
	a, err := w.start(start, request.Communication, request.Mode)
	if err != nil {
		return nil, err
	}
	goal := request.Goal
	if goal == "" {
		goal = request.Name
	}
	_, _ = w.Store.AddTask(request.Session, goal, "ask", a.ID, "", "", 0, nil)
	return a, nil
}

// Reply sends your words to an agent that has stopped, and puts it in the
// conversation you wrote from.
func (w *Work) Reply(session, agentID, text string, images []string, communication, mode string) (*Agent, error) {
	a, err := w.Agents.Get(agentID)
	if err != nil {
		return nil, err
	}
	if !settled(a.Status) {
		if a.Status == NeedsApproval {
			return nil, httpErr(409, "That agent is waiting for your yes or no on a tool; reply yes or no.")
		}
		return nil, httpErr(409, "That agent is still working.")
	}
	if strings.HasPrefix(a.Label, AskLabelPrefix) {
		if err := w.Agents.SetPermissionMode(agentID, AskPermissionMode(mode)); err != nil {
			return nil, err
		}
	}
	if rules := Rules(communication, mode); rules != "" {
		text += "\n\n(Norn: " + rules + ")"
	}
	prompted, err := w.Agents.Prompt(agentID, text, images, false)
	if err != nil {
		return nil, err
	}
	if session != "" {
		_ = w.Store.Bind(agentID, session, communication, mode, signatureOf(prompted))
	}
	_ = w.Store.ReopenTask(agentID)
	return prompted, nil
}

// Tell passes a message to an agent, after its current turn if it is busy.
func (w *Work) Tell(agentID, text string) (*Agent, error) {
	return w.Agents.Prompt(agentID, text, nil, true)
}

// --- parts one agent asks for ------------------------------------------------------

// actOnNotes starts the parts an agent asked for and passes on what one
// part tells another. False when a part had to wait for room, so the note
// is acted on again next time.
func (w *Work) actOnNotes(ctx context.Context, a *Agent, notes string) bool {
	task, err := w.Store.TaskOfAgent(a.ID)
	if err != nil || task == nil {
		return true
	}
	projects := projectNames(FindProjects(w.Agents.roots[0]))
	if wanted := NeededParts(notes, projects); len(wanted) > 0 && task.Kind != PhasePlan && (task.Kind != "code" || task.Branch != nil) {
		var busy []string
		for _, part := range wanted {
			handed := w.startPart(ctx, task, part)
			busy = append(busy, handed.Busy...)
		}
		if len(busy) > 0 {
			w.say(ctx, task.Session, fmt.Sprintf("The %s part%s to start: the host already runs as many agents as it may. It starts when one finishes.", strings.Join(busy, " and "), map[bool]string{true: "s wait", false: " waits"}[len(busy) > 1]))
			return false
		}
	}
	if task.PartOf == nil {
		return true
	}
	parts, _ := w.Store.PartsOf(*task.PartOf)
	from := "other"
	if task.Project != nil {
		from = *task.Project
	}
	for _, message := range PartMessages(notes, projects) {
		var to *Task
		for i := len(parts) - 1; i >= 0; i-- {
			if parts[i].Project != nil && *parts[i].Project == message.Project && parts[i].Agent != a.ID && parts[i].Agent != "" {
				to = &parts[i]
				break
			}
		}
		if to == nil {
			continue
		}
		if _, err := w.Tell(to.Agent, fmt.Sprintf("The %s part says: %s", from, message.Task)); err != nil {
			w.say(ctx, task.Session, fmt.Sprintf("Could not tell the %s part \"%s\": %v", message.Project, message.Task, err))
			continue
		}
		w.say(ctx, task.Session, fmt.Sprintf("The %s part told the %s part: %s", from, message.Project, message.Task))
	}
	return true
}

func projectNames(projects []Project) []string {
	names := make([]string, len(projects))
	for i, p := range projects {
		names[i] = p.Name
	}
	return names
}

// startPart adds a project to a task, on the task's branch name.
func (w *Work) startPart(ctx context.Context, of *Task, part ProjectTask) Handed {
	binding, _ := w.Store.BindingOf(of.Agent)
	communication, mode := "", ""
	if binding != nil {
		communication, mode = binding.Communication, binding.Mode
	}
	if of.Kind == "ask" || of.Branch == nil {
		// A question agent found code to change: a coding task of its own.
		request := CodeRequest{Session: of.Session, Prompt: of.Goal + "\n\nThe agent that looked into it says " + part.Project + " needs: " + part.Task,
			Name: ShortTask(of.Goal, 50), Projects: []string{part.Project}, Communication: communication, Mode: mode, Goal: of.Goal}
		handed := w.Code(request, nil)
		w.record(of.Session, of.Goal, &handed)
		if len(handed.Parts) > 0 {
			w.say(ctx, of.Session, handed.Answer)
		}
		return handed
	}
	group, err := w.Store.MakeParts(of.ID)
	if err != nil {
		return Handed{}
	}
	have, _ := w.Store.PartsOf(group)
	var projects []string
	for _, p := range have {
		if p.Project != nil {
			if *p.Project == part.Project {
				return Handed{}
			}
			projects = append(projects, *p.Project)
		}
	}
	if len(have) >= MaxParts {
		w.say(ctx, of.Session, fmt.Sprintf("That task already has %d parts; start %s as a task of its own.", MaxParts, part.Project))
		return Handed{}
	}
	from := "other"
	if of.Project != nil {
		from = *of.Project
	}
	request := CodeRequest{Session: of.Session, Prompt: fmt.Sprintf("%s\n\nThe %s part's agent says this part needs: %s", of.Goal, from, part.Task),
		Name: ShortTask(of.Goal, 50), Projects: []string{part.Project}, Communication: communication, Mode: mode, Goal: of.Goal}
	if of.GoalID != nil {
		if goal, _ := w.Store.Goal(*of.GoalID); goal != nil {
			request.Model = w.goalModel(goal, PhaseCode)
		}
	}
	handed := w.Code(request, &joining{slug: strings.TrimPrefix(*of.Branch, "agent/"), projects: projects})
	handed.partOf, handed.goalID = group, of.GoalID
	w.record(of.Session, of.Goal, &handed)
	if len(handed.Parts) > 0 {
		w.say(ctx, of.Session, handed.Answer)
		if of.GoalID != nil {
			if goal, _ := w.Store.Goal(*of.GoalID); goal != nil && !slices.Contains(goal.Repos, part.Project) {
				_ = w.Store.UpdateGoal(goal.ID, nil, append(goal.Repos, part.Project), nil)
			}
		}
	}
	return handed
}

// say posts Sindri's own line into a conversation.
func (w *Work) say(ctx context.Context, session, text string) {
	if err := w.Norn.Post(ctx, session, "", "", text); err != nil {
		w.logf("could not post to the conversation: %v", err)
	}
}

// --- the feed --------------------------------------------------------------------------

// signatureOf is what the conversation was last told about an agent: a
// change in it is worth a message.
func signatureOf(a *Agent) string {
	status := a.Status
	if status == Done {
		status = Waiting
	}
	var pending []string
	for _, p := range a.Pending {
		pending = append(pending, p.RequestID)
	}
	return fmt.Sprintf("%s|%s|%d", status, strings.Join(pending, ","), len(a.LastText))
}

var regexpParagraph = regexp.MustCompile(`\n\s*\n`)

func lastParagraph(text string) string {
	paragraphs := regexpParagraph.Split(strings.TrimSpace(text), -1)
	return strings.TrimSpace(paragraphs[len(paragraphs)-1])
}

// PostFor is what the conversation is told about an agent now; empty when nothing.
func PostFor(a *Agent, communication, lastError string) string {
	concise := communication == "concise"
	switch a.Status {
	case NeedsApproval:
		if len(a.Pending) > 0 && len(a.Pending[0].Questions) > 0 {
			return "Asks you:\n\n" + QuestionsText(a.Pending[0].Questions)
		}
		wants := "a tool"
		if len(a.Pending) > 0 {
			wants = a.Pending[0].Summary
		}
		if concise {
			return "Run " + wants + "? yes or no."
		}
		return "Wants to run " + wants + ". Reply yes to allow it, or no (and why) to deny it."
	case Waiting, Done:
		text := strings.TrimSpace(a.LastText)
		if concise && a.AsksForReply() {
			text = lastParagraph(a.LastText)
		}
		if text == "" {
			return "Finished, without a message."
		}
		return text
	case Failed:
		switch {
		case lastError != "":
			return "Failed: " + lastError
		case a.LastText != "":
			return "Failed: " + a.LastText
		}
		return "Failed."
	case Aborted:
		return "Stopped."
	}
	return ""
}

func outcomeOf(a *Agent) string {
	switch a.Status {
	case Waiting, Done:
		if a.AsksForReply() {
			return "asked"
		}
		return "done"
	case Failed:
		return "failed"
	case Aborted:
		return "stopped"
	}
	return ""
}

type snapshot struct {
	agent     Agent
	lastError string
	merged    bool
	// turnDone is whether the agent's last event is a turn that ended well,
	// not an interruption, an exit or a restart.
	turnDone bool
}

func (w *Work) snapshots() []snapshot {
	w.Agents.mu.Lock()
	defer w.Agents.mu.Unlock()
	var list []snapshot
	for _, a := range w.Agents.listLocked() {
		s := snapshot{agent: *a}
		s.agent.Pending = slices.Clone(a.Pending)
		s.agent.Log = nil
		s.turnDone = len(a.Log) > 0 && a.Log[len(a.Log)-1].Kind == "result"
		for i := len(a.Log) - 1; i >= 0; i-- {
			if a.Log[i].Kind == "error" {
				s.lastError = a.Log[i].Text
				break
			}
		}
		list = append(list, s)
	}
	return list
}

// Feed is one pass over every agent: approvals, notes, follow-through, and
// what changed posted into its conversation. A pass still running when the
// next is due is skipped.
func (w *Work) Feed(ctx context.Context) error {
	if !w.feeding.TryLock() {
		return nil
	}
	defer w.feeding.Unlock()
	automation := w.Automation()
	for _, snap := range w.snapshots() {
		a := &snap.agent
		if automation.AutoAllow {
			w.autoAllow(a)
		}
		binding, err := w.Store.BindingOf(a.ID)
		if err != nil || binding == nil {
			continue
		}
		// What is said for the message the agent works on carries its timing.
		ctx := w.timing(ctx, a.ID)
		var fresh []string
		lastNote := binding.NotesSeen
		for _, n := range a.Notes {
			if n.N > binding.NotesSeen {
				fresh = append(fresh, n.Text)
				lastNote = n.N
			}
		}
		if len(fresh) > 0 && w.actOnNotes(ctx, a, strings.Join(fresh, "\n")) {
			_ = w.Store.SetNotesSeen(a.ID, lastNote)
		}
		if automation.FollowThrough && w.retryFailedCheck(ctx, a, binding.Session) {
			continue
		}
		if automation.FollowThrough {
			w.checkFinished(&snap, binding.Session)
		}
		signature := signatureOf(a)
		if signature == binding.Seen {
			continue
		}
		_ = w.Store.SetSeen(a.ID, signature)
		if a.Status == Starting || a.Status == Working {
			_ = w.Store.ReopenTask(a.ID)
		}
		if picked := PickedTask(a.Result + "\n" + a.LastText); picked != "" && Relabel(a.Label, picked) != a.Label {
			if renamed, err := w.Agents.Rename(a.ID, Relabel(a.Label, picked)); err == nil {
				a.Label = renamed.Label
			}
		}
		if outcome := outcomeOf(a); outcome == "done" && w.handOver(a) == errHandOverLater {
			_ = w.Store.SetSeen(a.ID, binding.Seen)
			continue
		}
		if outcome := outcomeOf(a); outcome != "" {
			result := snap.lastError
			if result == "" {
				result = a.LastText
			}
			if outcome == "failed" && a.UsageLimited && a.Worktree != nil {
				_ = w.Store.Schedule(a.ID, Scheduled{AgentID: a.ID, NextTryAt: w.Store.now().Add(scheduledRetry).UnixMilli()},
					strings.TrimSpace("Waiting for Claude usage before continuing. "+result))
			} else {
				if outcome == "stopped" {
					result = ""
				}
				if outcome == "done" && w.removeIfNoChanges(&snap) {
					outcome = "no-changes"
				}
				_ = w.Store.EndTask(a.ID, outcome, result)
			}
		}
		said := *a
		if (a.Status == Waiting || a.Status == Done) && a.Result != "" {
			said.LastText = a.Result
		}
		if message := PostFor(&said, binding.Communication, snap.lastError); message != "" {
			if err := w.Norn.Post(ctx, binding.Session, a.ID, TaskOf(a.Label), message); err != nil {
				w.logf("could not post an agent's message: %v", err)
				_ = w.Store.SetSeen(a.ID, binding.Seen)
			}
		}
		if outcome := outcomeOf(a); outcome != "" {
			w.settled(ctx, a, outcome, snap.lastError)
		}
	}
	w.retryScheduled(ctx)
	return nil
}

// removeIfNoChanges removes a finished goal part's worktree and branch when
// the branch holds no work, so there is nothing of it left to review. Only a
// turn that ended well with a final message counts: an agent stopped, killed
// or restarted mid-work keeps its worktree to be resumed in.
func (w *Work) removeIfNoChanges(snap *snapshot) bool {
	a := &snap.agent
	if a.Worktree == nil || !snap.turnDone || strings.TrimSpace(a.LastText) == "" {
		return false
	}
	task, err := w.Store.TaskOfAgent(a.ID)
	if err != nil || task == nil || task.GoalID == nil {
		return false
	}
	removed, err := w.Agents.RemoveIfEmpty(a.ID)
	if err != nil {
		w.logf("could not remove an unchanged worktree: %v", err)
	}
	return removed
}

// autoAllow answers the pending calls the approval rules allow, and writes each down.
func (w *Work) autoAllow(a *Agent) {
	if a.Status != NeedsApproval {
		return
	}
	folders := []string{a.Cwd}
	if a.Worktree != nil {
		folders = []string{a.Worktree.Path, a.Cwd}
	}
	for _, call := range a.Pending {
		rule := AutoAllowRule(call.ToolName, call.Input, folders)
		if rule == "" {
			continue
		}
		if _, err := w.Agents.Answer(a.ID, call.RequestID, true, ""); err == nil {
			_ = w.Store.AddAutoAllowed(a.ID, call.ToolName, call.Summary, rule)
		}
	}
}

// retryFailedCheck sends failed tests back to the agent, once per task.
func (w *Work) retryFailedCheck(ctx context.Context, a *Agent, session string) bool {
	if a.Worktree == nil || a.Check == nil || a.Check.Status != "failed" || a.AsksForReply() || (a.Status != Waiting && a.Status != Done) || !exists(a.Cwd) || a.Worktree.IsLanded() {
		return false
	}
	key := "follow-through-retried:" + a.ID
	if task, _ := w.Store.TaskOfAgent(a.ID); task != nil {
		key = fmt.Sprintf("follow-through-retried:%d", task.ID)
	}
	var head string
	if w.Store.Setting(key, &head) {
		return false
	}
	_ = w.Store.SetSetting(key, a.Check.Head)
	if _, err := w.Tell(a.ID, RetryPrompt(a.Check)); err != nil {
		w.logf("could not send the failed tests back: %v", err)
		return false
	}
	if err := w.Norn.Post(ctx, session, a.ID, TaskOf(a.Label), fmt.Sprintf("Tests failed (`%s`); sent the failure back to fix, once.", a.Check.Command)); err != nil {
		w.logf("could not post to the conversation: %v", err)
	}
	return true
}

// checkFinished asks a model, once per goal part, whether the turn that just
// ended did the whole goal, and sends the missing pieces back when it did
// not. The answer takes seconds, so it runs beside the feed: the part shows
// done until the agent picks the work up again.
func (w *Work) checkFinished(snap *snapshot, session string) {
	a := &snap.agent
	if a.Worktree == nil || !snap.turnDone || a.AsksForReply() || strings.TrimSpace(a.LastText) == "" || !exists(a.Cwd) || a.Worktree.IsLanded() {
		return
	}
	if a.Check != nil && (a.Check.Status == "running" || a.Check.Status == "failed") {
		return // the tests go first: retryFailedCheck sends a failure back
	}
	task, err := w.Store.TaskOfAgent(a.ID)
	if err != nil || task == nil || task.GoalID == nil {
		return
	}
	key := fmt.Sprintf("follow-through-finished:%d", task.ID)
	var seen string
	if w.Store.Setting(key, &seen) {
		return
	}
	goal, err := w.Store.Goal(*task.GoalID)
	if err != nil || goal == nil {
		return
	}
	_ = w.Store.SetSetting(key, a.Worktree.Head())
	complete := w.complete
	if complete == nil {
		complete = w.Agents.Complete
	}
	prompt := finishedQuestion(goal, a)
	id, label := a.ID, TaskOf(a.Label)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), CompleteTimeout)
		defer cancel()
		answer, err := complete(ctx, CompleteRequest{System: UnfinishedSystem, Prompt: prompt})
		if err != nil {
			w.logf("could not check whether a goal part finished: %v", err)
			return
		}
		missing := ReadUnfinished(answer.Text)
		if len(missing) == 0 {
			return
		}
		if _, err := w.Tell(id, UnfinishedPrompt(missing)); err != nil {
			w.logf("could not send the missing pieces back: %v", err)
			return
		}
		note := "Stopped before the goal was done; sent it back to finish, once. Missing: " + strings.Join(missing, "; ") + "."
		if err := w.Norn.Post(ctx, session, id, label, note); err != nil {
			w.logf("could not post to the conversation: %v", err)
		}
	}()
}

// finishedQuestion is the goal and what a part did, for UnfinishedSystem.
func finishedQuestion(goal *Goal, a *Agent) string {
	lines := []string{"Goal: " + goal.Title}
	if goal.Context != "" {
		lines = append(lines, goal.Context)
	}
	lines = append(lines, "", "Repository of this part: "+a.Cwd, "", "The agent's final message:", strings.TrimSpace(a.LastText), "", "Commits:")
	wt := a.Worktree
	for _, c := range wt.commitsIn(wt.Base + ".." + wt.Branch) {
		lines = append(lines, "- "+c.Subject)
	}
	lines = append(lines, "", "Changed files:")
	for _, f := range wt.numstat(wt.Base + "..." + wt.Branch) {
		lines = append(lines, "- "+f.Path)
	}
	text := strings.Join(lines, "\n")
	return text[:min(len(text), 12000)]
}

// retryScheduled starts the tasks waiting for room or for Claude usage, when due.
func (w *Work) retryScheduled(ctx context.Context) {
	tasks, err := w.Store.ScheduledTasks()
	if err != nil {
		return
	}
	now := w.Store.ms()
	for _, task := range tasks {
		if task.Scheduled == nil || task.Scheduled.NextTryAt > now {
			continue
		}
		var a *Agent
		if task.Scheduled.AgentID != "" {
			a, err = w.Agents.ResumeScheduled(task.Scheduled.AgentID, "Claude usage is available again. Continue the task from where you stopped: "+task.Goal)
		} else {
			var start StartRequest
			if json.Unmarshal([]byte(task.Scheduled.Prompt), &start) != nil {
				continue
			}
			binding := &Binding{}
			if b, _ := w.Store.BindingOf(task.Agent); b != nil {
				binding = b
			}
			a, err = w.start(start, binding.Communication, binding.Mode)
		}
		if err != nil {
			next := *task.Scheduled
			next.NextTryAt, next.Retries = w.Store.now().Add(scheduledRetry).UnixMilli(), next.Retries+1
			_, _ = w.Store.db.Exec(`UPDATE tasks SET scheduled = ? WHERE id = ?`, mustJSON(next), task.ID)
			continue
		}
		_ = w.Store.Unschedule(task.ID, a.ID)
		if a.Worktree != nil {
			_, _ = w.Store.db.Exec(`UPDATE tasks SET branch = ? WHERE id = ?`, a.Worktree.Branch, task.ID)
		}
		w.say(ctx, task.Session, fmt.Sprintf("Started the waiting %s part.", nullString(task.Project, "coding")))
	}
}

func nullString(text *string, fallback string) string {
	if text == nil {
		return fallback
	}
	return *text
}

// --- the ledger ---------------------------------------------------------------------------

// TaskView is a task with its live status.
type TaskView struct {
	Task
	// Status is needs-you, running, done, no-changes, failed, stopped, gone or scheduled.
	Status       string  `json:"status"`
	Label        *string `json:"label"`
	LastActivity int64   `json:"lastActivity"`
	Merged       bool    `json:"merged"`
	// MergedAt is when the agent's branch merged; 0 when it has not.
	MergedAt int64 `json:"mergedAt,omitempty"`
	// Activity says why a finished agent still counts as running: screenshots while its pictures are taken.
	Activity string `json:"activity,omitempty"`
}

func liveStatus(a *Agent) string {
	switch a.Status {
	case NeedsApproval:
		return "needs-you"
	case Starting, Working:
		return "running"
	case Waiting, Done:
		if a.AsksForReply() {
			return "needs-you"
		}
		return "done"
	case Failed:
		return "failed"
	}
	return "stopped"
}

// TaskViews is tasks with their agents' live state.
func (w *Work) TaskViews(tasks []Task) []TaskView {
	byID := map[string]snapshot{}
	for _, s := range w.snapshots() {
		byID[s.agent.ID] = s
	}
	latest := map[string]int64{}
	for _, t := range tasks {
		latest[t.Agent] = max(latest[t.Agent], t.ID)
	}
	// photographing is the agents whose pictures are still being taken: their work is not ready to review yet.
	photographing := map[string]bool{}
	for _, s := range byID {
		if s.agent.ScreenshotFor != "" && busy(s.agent.Status) {
			photographing[s.agent.ScreenshotFor] = true
		}
	}
	views := make([]TaskView, len(tasks))
	for i, t := range tasks {
		s, known := byID[t.Agent]
		current := known && latest[t.Agent] == t.ID
		view := TaskView{Task: t, LastActivity: max(t.At, deref(t.EndedAt))}
		switch {
		case current && (t.Outcome == nil || *t.Outcome == "asked"):
			view.Status = liveStatus(&s.agent)
		case t.Outcome != nil && *t.Outcome != "asked":
			view.Status = *t.Outcome
		case known:
			view.Status = "done"
		default:
			view.Status = "gone"
		}
		// A planning agent is running until its code agent has started, however quiet it is.
		if t.Kind == PhasePlan && t.Outcome == nil && view.Status == "done" {
			view.Status = "running"
		}
		// Pictures hold back review, not a branch already merged.
		if current && view.Status == "done" && photographing[t.Agent] && (s.agent.Worktree == nil || !s.agent.Worktree.IsLanded()) {
			view.Status, view.Activity = "running", "screenshots"
		}
		if known {
			label := s.agent.Label
			view.Label = &label
			view.Merged = s.agent.Worktree != nil && s.agent.Worktree.IsLanded()
			if view.Merged {
				view.MergedAt = s.agent.MergedAt
			}
			if current {
				view.LastActivity = max(view.LastActivity, s.agent.LastActivity)
			}
		}
		views[i] = view
	}
	return views
}

func deref(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

// askAllowed are the tools a question agent uses without asking: reading,
// your services read-only, and your Claude Code transcripts.
func (w *Work) askAllowed() []string {
	allowed := append(append([]string{}, AskAllowed...), ReadOnlyMCPTools()...)
	if w.Transcripts != "" {
		allowed = append(allowed, "Read("+w.Transcripts+"/**)")
	}
	return allowed
}
