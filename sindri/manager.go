package sindri

// The coding agents: Claude Code (stream-json in and out, permissions asked
// over stdio) or GitHub Copilot CLI (one prompt per process, JSON lines
// out). Each runs on the host in your repos, usually in its own worktree.
// Ported from my-agent's runner/src/agents.ts.

import (
	"bufio"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Limits on what an agent may be started with.
const (
	maxToolRules     = 150
	maxToolRuleChars = 200
	maxSystemPrompt  = 8000
	stderrTail       = 2000
	persistedLog     = 50
	closeGrace       = 5 * time.Second
	taskChars        = 8000
	checkOutputKept  = 4000
	rebaseRule       = "Bash(git rebase:*)"
)

// StartRequest is POST /v1/agents.
type StartRequest struct {
	Cwd            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	Label          string `json:"label,omitempty"`
	PermissionMode string `json:"permissionMode,omitempty"`
	Model          string `json:"model,omitempty"`
	AddRoots       bool   `json:"addRoots,omitempty"`
	// Handoff is a planning agent's code agent, a StartRequest as JSON: started on the plan model's finish (plan.go).
	Handoff         string   `json:"handoff,omitempty"`
	Worktree        bool     `json:"worktree,omitempty"`
	Slug            string   `json:"slug,omitempty"`
	AllowedTools    []string `json:"allowedTools,omitempty"`
	DisallowedTools []string `json:"disallowedTools,omitempty"`
	// AskTools are rules Claude asks you for every time, even in auto mode.
	AskTools []string `json:"askTools,omitempty"`
	NoTools  bool     `json:"noTools,omitempty"`
	// NoRemote keeps a helper agent off Remote Control, so claude.ai/code
	// lists only the agents worth following; POST .../remote still joins it.
	NoRemote           bool   `json:"noRemote,omitempty"`
	AppendSystemPrompt string `json:"appendSystemPrompt,omitempty"`
	Engine             string `json:"engine,omitempty"`
	// Session is the Norn conversation the agent posts what it says into.
	Session string `json:"session,omitempty"`
}

// ManagerOptions configure the manager.
type ManagerOptions struct {
	ClaudeBin, CopilotBin string
	// CopilotHome is where Copilot CLI keeps its sessions (COPILOT_HOME), read for their tokens.
	CopilotHome string
	Roots       []string
	StatePath   string
	MaxRunning  int
	Idle        time.Duration
	// RemoteControl turns on Remote Control for every Claude process Sindri
	// starts, except helpers started with NoRemote, so its sessions can be
	// followed and steered from claude.ai/code and the Claude app.
	RemoteControl bool
}

type live struct {
	command  *exec.Cmd
	stdin    io.WriteCloser
	baseCost float64
	aborted  bool
	detached bool
	done     chan struct{}
}

// Manager holds every agent.
type Manager struct {
	options ManagerOptions
	roots   []string

	// OnUsage is told each finished Claude turn, for the usage ledger; nil is off.
	OnUsage func(UsageEntry)

	mu     sync.Mutex
	agents map[string]*Agent
	live   map[string]*live
	checks map[string]map[string]CheckResult
	saving *time.Timer
	// retake is the agents whose screenshots a restart stopped.
	retake []string
	// herdr runs question agents in its panes while herdrUp; nil is off.
	herdr   *Herdr
	herdrUp bool
	// opencode runs agents with engine "opencode" while opencodeUp; nil is off.
	opencode   *OpencodeClient
	opencodeUp bool
	claudeDir  string
	delivering map[string]bool
	// stopping is set once Shutdown begins: the exits it causes are not failures.
	stopping bool
	logf     func(string, ...any)
	now      func() time.Time
	// OnChange is told when an agent changes, so its messages reach Norn soon.
	OnChange func(id string)
	// login is Claude Code's sign-in, run from the dashboard (claudelogin.go).
	login *ClaudeLogin
}

// Login is Claude Code's sign-in.
func (m *Manager) Login() *ClaudeLogin {
	return m.login
}

// NewManager loads the agents kept at the state path.
func NewManager(options ManagerOptions, logf func(string, ...any)) (*Manager, error) {
	if options.CopilotHome == "" {
		options.CopilotHome = copilotHome()
	}
	m := &Manager{options: options, agents: map[string]*Agent{}, live: map[string]*live{}, checks: map[string]map[string]CheckResult{}, logf: logf, now: time.Now, login: NewClaudeLogin(options.ClaudeBin)}
	for _, root := range options.Roots {
		real, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil, fmt.Errorf("root %s: %w", root, err)
		}
		m.roots = append(m.roots, real)
	}
	if len(m.roots) == 0 {
		return nil, fmt.Errorf("no project root")
	}
	m.load()
	return m, nil
}

func (m *Manager) ms() int64 { return m.now().UnixMilli() }

func (m *Manager) worktreesRoot() string { return filepath.Join(m.roots[0], ".agent-worktrees") }

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func toolRules(rules []string, name string) error {
	if len(rules) > maxToolRules {
		return httpErr(400, "`%s` must be at most %d rules of at most %d characters", name, maxToolRules, maxToolRuleChars)
	}
	for _, rule := range rules {
		if rule == "" || len(rule) > maxToolRuleChars {
			return httpErr(400, "`%s` must be at most %d rules of at most %d characters", name, maxToolRules, maxToolRuleChars)
		}
	}
	return nil
}

// List is every agent, the most recently active first.
func (m *Manager) List() []*Agent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked()
}

func (m *Manager) listLocked() []*Agent {
	list := make([]*Agent, 0, len(m.agents))
	for _, a := range m.agents {
		list = append(list, a)
	}
	slices.SortFunc(list, func(a, b *Agent) int { return int(b.LastActivity - a.LastActivity) })
	return list
}

// Get is one agent.
func (m *Manager) Get(id string) (*Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getLocked(id)
}

func (m *Manager) getLocked(id string) (*Agent, error) {
	a, ok := m.agents[id]
	if !ok {
		return nil, httpErr(404, "no agent %s", id)
	}
	return a, nil
}

func (m *Manager) allowedCwd(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		return "", httpErr(400, "`cwd` must be a directory path")
	}
	path := cwd
	if !filepath.IsAbs(path) {
		path = filepath.Join(m.roots[0], cwd)
	}
	if !exists(path) {
		for _, project := range FindProjects(m.roots[0]) {
			if project.Name == cwd {
				path = project.Path
			}
		}
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", httpErr(400, "no such directory: %s", cwd)
	}
	for _, root := range m.roots {
		if real == root || strings.HasPrefix(real, root+"/") {
			return real, nil
		}
	}
	return "", httpErr(403, "%s is outside %s", real, strings.Join(m.roots, ", "))
}

// ensureCapacityLocked makes room for one more process, closing the agent
// idle longest; 429 when every running agent is at work.
func (m *Manager) ensureCapacityLocked() error {
	if len(m.live) < m.options.MaxRunning {
		return nil
	}
	var oldest *Agent
	for id := range m.live {
		if a := m.agents[id]; a != nil && a.Status == Waiting && (oldest == nil || a.LastActivity < oldest.LastActivity) {
			oldest = a
		}
	}
	if oldest == nil {
		return httpErr(429, "%d agents already running; wait for one to finish or abort one", len(m.live))
	}
	process := m.live[oldest.ID]
	delete(m.live, oldest.ID)
	process.detached = true
	oldest.Status = Done
	oldest.addLog(LogEntry{At: m.ms(), Kind: "exit", Text: "closed while idle to make room for another agent"})
	_ = process.stdin.Close()
	return nil
}

// Start starts an agent.
func (m *Manager) Start(request StartRequest) (*Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startLocked(request)
}

func (m *Manager) startLocked(request StartRequest) (*Agent, error) {
	cwd, err := m.allowedCwd(request.Cwd)
	if err != nil {
		return nil, err
	}
	prompt := strings.TrimSpace(request.Prompt)
	if prompt == "" {
		return nil, httpErr(400, "`prompt` must be a non-empty string")
	}
	mode := request.PermissionMode
	if mode == "" {
		mode = "default"
	}
	if !slices.Contains(PermissionModes, mode) {
		return nil, httpErr(400, "`permissionMode` must be one of %s", strings.Join(PermissionModes, ", "))
	}
	if request.Slug != "" && !Slug.MatchString(request.Slug) {
		return nil, httpErr(400, "`slug` must be lowercase letters, digits and dashes, at most 60")
	}
	if err := toolRules(request.AllowedTools, "allowedTools"); err != nil {
		return nil, err
	}
	if err := toolRules(request.DisallowedTools, "disallowedTools"); err != nil {
		return nil, err
	}
	if err := toolRules(request.AskTools, "askTools"); err != nil {
		return nil, err
	}
	if len(request.AppendSystemPrompt) > maxSystemPrompt {
		return nil, httpErr(400, "`appendSystemPrompt` must be a string of at most %d characters", maxSystemPrompt)
	}
	engine := request.Engine
	if engine == "" {
		engine = "claude"
	}
	if !slices.Contains(Engines, engine) && (engine != "opencode" || m.opencode == nil) {
		return nil, httpErr(400, "`engine` must be one of %s", strings.Join(Engines, ", "))
	}
	if engine == "copilot" && !m.CopilotOn() {
		return nil, httpErr(400, "Copilot is off here (COPILOT_BIN=off)")
	}
	if engine == "claude" && !m.ClaudeOn() {
		return nil, httpErr(400, "Claude is off here (CLAUDE_BIN=off)")
	}
	if engine != "claude" && request.NoTools {
		return nil, httpErr(400, "`noTools` is for Claude only: Copilot and OpenCode have no way to start without their built-in tools and MCP servers")
	}
	toHerdr := m.herdrTakes(request)
	if !toHerdr && engine != "opencode" {
		if err := m.ensureCapacityLocked(); err != nil {
			return nil, err
		}
	}
	label := strings.TrimSpace(request.Label)
	if label == "" {
		label = prompt
	}
	label = string([]rune(label)[:min(60, len([]rune(label)))])
	root := m.worktreesRoot()
	id := newID()
	shots := m.shotDir(id)
	allowed := make([]string, len(request.AllowedTools))
	for i, rule := range request.AllowedTools {
		allowed[i] = strings.NewReplacer("{worktrees}", root, "{shots}", shots).Replace(rule)
	}
	system := request.AppendSystemPrompt
	if strings.Contains(system, "{shots}") {
		_ = os.MkdirAll(shots, 0o755)
		system = strings.ReplaceAll(system, "{shots}", shots)
	}
	var worktree *Worktree
	if request.Worktree {
		repo := RepoRoot(cwd)
		if repo == "" {
			return nil, httpErr(400, "%s is not in a git repository, so it cannot have a worktree", cwd)
		}
		worktree, err = CreateWorktree(repo, root, label, request.Slug)
		if err != nil {
			return nil, httpErr(500, "could not create a worktree: %s", firstLine(err))
		}
		cwd = worktree.Path
		_ = os.MkdirAll(filepath.Join(root, ".plans"), 0o755)
		slug := strings.TrimPrefix(worktree.Branch, "agent/")
		for i := range allowed {
			allowed[i] = strings.ReplaceAll(allowed[i], "{slug}", slug)
		}
		system = strings.NewReplacer("{slug}", slug, "{branch}", worktree.Branch,
			"{base}", fmt.Sprintf("%s (%s)", worktree.Base, worktree.BaseCommit), "{path}", worktree.Path).Replace(system)
	}
	system = strings.ReplaceAll(system, "{worktrees}", root)
	now := m.ms()
	a := &Agent{
		ID: id, Label: label, Cwd: cwd, PermissionMode: mode, Model: request.Model, AddRoots: request.AddRoots,
		Worktree: worktree, AllowedTools: allowed, DisallowedTools: request.DisallowedTools, AskTools: request.AskTools, NoTools: request.NoTools,
		NoRemote: request.NoRemote, AppendSystemPrompt: system, Task: prompt[:min(len(prompt), taskChars)], Status: Starting, Pending: []Pending{},
		StartedAt: now, LastActivity: now, Log: []LogEntry{}, Session: request.Session,
	}
	if engine == "copilot" {
		a.Engine = "copilot"
	}
	if len(a.AllowedTools) == 0 {
		a.AllowedTools = nil
	}
	if toHerdr {
		m.startHerdrLocked(a, prompt)
		return a, nil
	}
	if engine == "opencode" {
		m.startOpencodeLocked(a, prompt)
		return a, nil
	}
	m.agents[a.ID] = a
	if err := m.beginLocked(a, prompt, false, nil, false); err != nil {
		return nil, err
	}
	return a, nil
}

func (m *Manager) beginLocked(a *Agent, text string, resume bool, images []any, handoff bool) error {
	if a.Engine == "copilot" {
		if !a.CopilotSession && !handoff && a.AppendSystemPrompt != "" {
			text = "<instructions>\n" + a.AppendSystemPrompt + "\n</instructions>\n\n" + text
		}
		return m.launchCopilotLocked(a, text)
	}
	if _, running := m.live[a.ID]; !running {
		if !m.ClaudeOn() {
			return httpErr(409, "Claude is off here (CLAUDE_BIN=off)")
		}
		if err := m.launchClaudeLocked(a, resume); err != nil {
			return err
		}
	}
	m.sendLocked(a, text, images)
	return nil
}

func (m *Manager) launchClaudeLocked(a *Agent, resume bool) error {
	a.ClaudeSession = true
	args := []string{"-p", "--output-format", "stream-json", "--input-format", "stream-json", "--verbose",
		"--permission-prompt-tool", "stdio", "--permission-mode", a.PermissionMode, "-n", a.Label}
	if resume {
		args = append(args, "--resume", a.ID)
	} else {
		args = append(args, "--session-id", a.ID)
	}
	if a.AddRoots {
		for _, root := range m.roots {
			args = append(args, "--add-dir", root)
		}
	}
	args = append(append(args, "--allowedTools", UploadsRule()), a.AllowedTools...)
	if len(a.DisallowedTools) > 0 {
		args = append(append(args, "--disallowedTools"), a.DisallowedTools...)
	}
	if settings := AskSettings(a.AskTools); settings != "" {
		args = append(args, "--settings", settings)
	}
	if a.NoTools {
		args = append(args, "--tools", "", "--strict-mcp-config")
	}
	if a.AppendSystemPrompt != "" {
		args = append(args, "--append-system-prompt", a.AppendSystemPrompt)
	}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	if err := m.watchLocked(a, m.options.ClaudeBin, args, false); err != nil {
		return err
	}
	if m.remoteLocked(a) {
		m.writeLocked(m.live[a.ID], RemoteControlRequest())
	}
	return nil
}

// remoteLocked says whether a Claude process joins Remote Control when it
// starts: every agent but helpers, when it is on, and any agent that was
// joined by hand before, so a resumed session keeps its claude.ai link.
func (m *Manager) remoteLocked(a *Agent) bool {
	if a.NoTools {
		return false
	}
	return a.RemoteURL != "" || (m.options.RemoteControl && !a.NoRemote)
}

// Remote joins an agent's Claude session to Remote Control on demand. A
// finished agent's process is resumed, with no prompt, and waits; the link
// arrives as remoteUrl once Claude has connected.
func (m *Manager) Remote(id string) (*Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.getLocked(id)
	if err != nil {
		return nil, err
	}
	if a.NoTools || a.Herdr != nil || a.Opencode != nil || a.Engine == "copilot" {
		return nil, httpErr(409, "only a Claude agent with tools that Sindri runs itself can join Remote Control")
	}
	if process, running := m.live[id]; running {
		m.writeLocked(process, RemoteControlRequest())
		return a, nil
	}
	if !m.ClaudeOn() {
		return nil, httpErr(409, "Claude is off here (CLAUDE_BIN=off)")
	}
	if !a.ClaudeSession {
		return nil, httpErr(409, "agent has no Claude session to resume yet")
	}
	if !exists(a.Cwd) {
		return nil, httpErr(410, "its folder %s is gone (the worktree was removed), so it cannot be resumed", a.Cwd)
	}
	if err := m.ensureCapacityLocked(); err != nil {
		return nil, err
	}
	if err := m.launchClaudeLocked(a, true); err != nil {
		return nil, err
	}
	if !m.remoteLocked(a) {
		m.writeLocked(m.live[id], RemoteControlRequest())
	}
	// No turn runs: the process waits for a message, from here or claude.ai,
	// and is closed when idle like any other.
	a.Status = Waiting
	a.addLog(LogEntry{At: m.ms(), Kind: "remote", Text: "resumed to join Remote Control"})
	m.touchLocked(a)
	return a, nil
}

// remoteControlID marks the control request that turns Remote Control on,
// so its answer is told from others.
const remoteControlID = "remote-control"

// RemoteControlRequest asks a headless Claude process to connect to Remote
// Control; it answers with the session's claude.ai link.
func RemoteControlRequest() map[string]any {
	return map[string]any{"type": "control_request", "request_id": remoteControlID,
		"request": map[string]any{"subtype": "remote_control", "enabled": true}}
}

func (m *Manager) launchCopilotLocked(a *Agent, text string) error {
	var allowed, denied []string
	for _, rule := range a.AllowedTools {
		if r := CopilotRule(rule); r != "" {
			allowed = append(allowed, r)
		}
	}
	for _, rule := range slices.Concat(a.DisallowedTools, a.AskTools) {
		if r := CopilotRule(rule); r != "" {
			denied = append(denied, r)
		}
	}
	args := []string{"-p", text, "--output-format", "json", "--no-ask-user", "--no-color", "--secret-env-vars", "SINDRI_TOKENS,NORN_TOKEN"}
	if a.CopilotSession {
		args = append(args, "--resume", a.ID)
	} else {
		args = append(args, "--session-id", a.ID, "-n", a.Label)
	}
	if a.AddRoots {
		for _, root := range m.roots {
			args = append(args, "--add-dir", root)
		}
	}
	switch a.PermissionMode {
	case "auto":
		args = append(args, "--allow-all-tools")
	case "plan":
		args = append(args, "--mode", "plan")
	default:
		if a.PermissionMode == "acceptEdits" {
			args = append(args, "--allow-tool", "write")
		}
		for _, rule := range allowed {
			args = append(args, "--allow-tool", rule)
		}
	}
	for _, rule := range denied {
		args = append(args, "--deny-tool", rule)
	}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	if err := m.watchLocked(a, m.options.CopilotBin, args, true); err != nil {
		return err
	}
	a.Status = Working
	a.addLog(LogEntry{At: m.ms(), Kind: "prompt", Text: text})
	m.touchLocked(a)
	return nil
}

// copilotUsageLocked writes down the model calls a Copilot agent made since
// it was last looked at, from its session's file (one process per prompt, so
// each exit is a turn's end), and keeps its credits so far.
func (m *Manager) copilotUsageLocked(a *Agent) {
	calls := copilotUsage(m.options.CopilotHome, a.ID)
	if len(calls) <= a.CopilotCalls {
		return
	}
	fresh := calls[a.CopilotCalls:]
	a.CopilotCalls = len(calls)
	var credits float64
	for _, e := range calls {
		credits += e.Credits
	}
	a.CopilotCredits = credits
	a.addLog(LogEntry{At: m.ms(), Kind: "result", Text: fmt.Sprintf("≈%.1f Copilot AI credits so far", credits)})
	if m.OnUsage == nil {
		return
	}
	for _, e := range fresh {
		e.Source, e.Agent, e.Session = "agent", a.ID, a.Session
		m.OnUsage(e)
	}
}

// watchLocked starts the CLI and reads its JSON lines until it exits.
func (m *Manager) watchLocked(a *Agent, bin string, args []string, copilot bool) error {
	command := exec.Command(bin, args...)
	command.Dir = a.Cwd
	command.Env = append(os.Environ(), "GIT_EDITOR=true")
	stdin, err := command.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := command.StderrPipe()
	if err != nil {
		return err
	}
	process := &live{command: command, stdin: stdin, baseCost: a.CostUSD, done: make(chan struct{})}
	if err := command.Start(); err != nil {
		a.addLog(LogEntry{At: m.ms(), Kind: "error", Text: fmt.Sprintf("could not start %s in %s: %v", engineOf(a), a.Cwd, err)})
		a.Status = Failed
		m.touchLocked(a)
		return httpErr(500, "could not start %s: %v", engineOf(a), err)
	}
	m.live[a.ID] = process
	a.Status, a.ExitCode = Starting, nil
	if copilot {
		_ = stdin.Close()
	}
	go func() {
		buffer, _ := io.ReadAll(io.LimitReader(stderr, 1<<20))
		m.mu.Lock()
		text := a.StderrTail + string(buffer)
		a.StderrTail = text[max(0, len(text)-stderrTail):]
		m.mu.Unlock()
	}()
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64<<10), 64<<20)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var event map[string]any
			if json.Unmarshal([]byte(line), &event) != nil {
				continue
			}
			m.mu.Lock()
			if m.live[a.ID] == process {
				m.onEventLocked(a, process, event, copilot)
			}
			m.mu.Unlock()
		}
		err := command.Wait()
		m.mu.Lock()
		m.onExitLocked(a, process, err, copilot)
		m.mu.Unlock()
		close(process.done)
	}()
	return nil
}

func engineOf(a *Agent) string {
	if a.Engine == "copilot" {
		return "copilot"
	}
	return "claude"
}

func (m *Manager) addBranchesLocked(a *Agent, event map[string]any) {
	for _, command := range bashCommands(event) {
		for _, made := range BranchesMade(command, a.Cwd) {
			if !slices.Contains(a.Branches, made) {
				a.Branches = append(a.Branches, made)
			}
		}
	}
}

func (m *Manager) onEventLocked(a *Agent, process *live, event map[string]any, copilot bool) {
	before := a.Status
	if copilot {
		a.applyCopilot(event, m.ms())
	} else {
		costBefore := a.CostUSD
		a.applyClaude(event, process.baseCost, m.ms())
		if m.OnUsage != nil && event["type"] == "result" {
			e := agentUsage(event)
			if models, ok := event["modelUsage"].(map[string]any); ok {
				for name := range models {
					e.Model = name
					break
				}
			}
			if e.Model == "" {
				e.Model = cmp.Or(a.Model, "default")
			}
			e.Source, e.Agent, e.Session, e.CostUSD = "agent", a.ID, a.Session, max(0, a.CostUSD-costBefore)
			e.ClaudeSession, _ = event["session_id"].(string)
			m.OnUsage(e)
		}
		if a.LoginExpired && event["type"] == "result" {
			m.login.MarkExpired(a.Result)
		}
	}
	m.addBranchesLocked(a, event)
	if !copilot && a.Status == Waiting && len(a.Queued) > 0 {
		queued := strings.Join(a.Queued, "\n\n")
		a.Queued = nil
		m.sendLocked(a, queued, nil)
	} else if !copilot && before != Waiting && a.Status == Waiting {
		m.insistOnShotsLocked(a)
		m.photographLocked(a)
		m.followThroughLocked(a)
	}
	m.touchLocked(a)
}

func (m *Manager) onExitLocked(a *Agent, process *live, err error, copilot bool) {
	if process.detached || m.live[a.ID] != process {
		return
	}
	delete(m.live, a.ID)
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		code = -1
	}
	a.ExitCode, a.Pending, a.Tool = &code, nil, ""
	stopped := !process.aborted && (m.stopping || killedBySignal(err))
	switch {
	case process.aborted:
		a.Status = Aborted
	case stopped:
		// A restart or a signal from outside ended it, not its own work: it
		// resumes on a follow-up like any finished agent.
		a.Status = Done
	case a.Status != Failed:
		a.Status = Done
		if code != 0 {
			a.Status = Failed
		}
	}
	text := fmt.Sprintf("exited (%d)", code)
	switch {
	case process.aborted:
		text = "aborted"
	case m.stopping:
		text = "stopped when Sindri restarted"
	case stopped:
		text = fmt.Sprintf("stopped by a signal (%d)", code)
	}
	a.addLog(LogEntry{At: m.ms(), Kind: "exit", Text: text})
	if copilot {
		m.copilotUsageLocked(a)
	}
	if copilot && a.Status == Done && len(a.Queued) > 0 && a.Engine == "copilot" {
		queued := strings.Join(a.Queued, "\n\n")
		a.Queued = nil
		_ = m.launchCopilotLocked(a, queued)
		return
	}
	if copilot && a.Status == Done {
		m.followThroughLocked(a)
	}
	if len(a.Queued) > 0 {
		a.addLog(LogEntry{At: m.ms(), Kind: "error", Text: fmt.Sprintf("dropped %d queued message%s: the process ended first", len(a.Queued), plural(len(a.Queued)))})
		a.Queued = nil
	}
	m.touchLocked(a)
}

func (m *Manager) sendLocked(a *Agent, text string, images []any) {
	process := m.live[a.ID]
	var content any = text
	if len(images) > 0 {
		content = append(append([]any{}, images...), map[string]any{"type": "text", "text": text})
	}
	m.writeLocked(process, map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}})
	if a.Status != Starting {
		a.Status = Working
	}
	logged := text
	if len(images) > 0 {
		logged = fmt.Sprintf("%s\n(+%d image%s)", text, len(images), plural(len(images)))
	}
	a.addLog(LogEntry{At: m.ms(), Kind: "prompt", Text: logged})
	m.touchLocked(a)
}

func (m *Manager) writeLocked(process *live, message any) {
	if process == nil {
		return
	}
	line, _ := json.Marshal(message)
	_, _ = process.stdin.Write(append(line, '\n'))
}

func (m *Manager) touchLocked(a *Agent) {
	a.LastActivity = m.ms()
	if m.saving == nil {
		m.saving = time.AfterFunc(500*time.Millisecond, func() {
			m.mu.Lock()
			m.saving = nil
			m.mu.Unlock()
			m.Save()
		})
	}
	if m.OnChange != nil {
		go m.OnChange(a.ID)
	}
}

// Prompt sends a follow-up; a finished session resumes. With queue, a busy
// turn is waited out instead of answered with a 409.
func (m *Manager) Prompt(id, text string, images []string, queue bool) (*Agent, error) {
	if m.worktreeGone(id) {
		m.close(id) // a session kept open in the removed folder starts again in the new one
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.getLocked(id)
	if err != nil {
		return nil, err
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, httpErr(400, "`text` must be a non-empty string")
	}
	if a.Worktree != nil && !busy(a.Status) && !a.Worktree.Usable() {
		a.Worktree.Retarget()
		fresh, err := a.Worktree.Restore()
		if err != nil {
			return nil, httpErr(410, "its folder %s is gone and could not be made again: %v", a.Cwd, err)
		}
		if fresh {
			// New work on a new branch: the goal is open again until it merges.
			a.MergedAt = 0
			text = FreshBranchNote(a.Worktree) + "\n\n" + text
			a.addLog(LogEntry{At: m.ms(), Kind: "prompt", Text: fmt.Sprintf("cut %s again from %s (%s) at %s, since the last of it merged", a.Worktree.Branch, a.Worktree.Base, a.Worktree.BaseCommit, a.Worktree.Path)})
		} else {
			a.addLog(LogEntry{At: m.ms(), Kind: "prompt", Text: "made its worktree again at " + a.Worktree.Path})
		}
	}
	if a.Herdr != nil {
		if busy(a.Status) && !queue {
			return nil, httpErr(409, "agent is %s; wait for the turn to end", a.Status)
		}
		if m.herdr == nil {
			return nil, httpErr(503, "this agent runs in herdr, and herdr is off here")
		}
		m.promptHerdrLocked(a, text, images)
		return a, nil
	}
	if a.Opencode != nil {
		if busy(a.Status) && !queue {
			return nil, httpErr(409, "agent is %s; wait for the turn to end", a.Status)
		}
		if len(images) > 0 {
			text += "\n\nImages to look at:\n" + strings.Join(images, "\n")
		}
		return a, m.promptOpencodeLocked(a, text)
	}
	_, running := m.live[id]
	if busy(a.Status) || (a.Engine == "copilot" && running) {
		if !queue {
			return nil, httpErr(409, "agent is %s; wait for the turn to end", a.Status)
		}
		a.Queued = append(a.Queued, text)
		a.addLog(LogEntry{At: m.ms(), Kind: "prompt", Text: "queued: " + text})
		m.touchLocked(a)
		return a, nil
	}
	if !running {
		if !exists(a.Cwd) {
			return nil, httpErr(410, "its folder %s is gone (the worktree was removed), so it cannot be resumed", a.Cwd)
		}
		if err := m.ensureCapacityLocked(); err != nil {
			return nil, err
		}
	}
	var blocks []any
	if len(images) > 0 {
		if blocks, err = ImageBlocks(images, a.Cwd, a.ID); err != nil {
			return nil, err
		}
	}
	if err := m.beginLocked(a, text, true, blocks, false); err != nil {
		return nil, err
	}
	return a, nil
}

// SetPermissionMode changes the permission mode an agent runs its next turns
// in. A running Claude process is switched in place; any other agent takes it
// on its next launch (a herdr pane keeps the mode it opened with).
func (m *Manager) SetPermissionMode(id, mode string) error {
	if !slices.Contains(PermissionModes, mode) {
		return httpErr(400, "`permissionMode` must be one of %s", strings.Join(PermissionModes, ", "))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.getLocked(id)
	if err != nil {
		return err
	}
	if a.PermissionMode == mode || a.NoTools {
		return nil
	}
	a.PermissionMode = mode
	if process, running := m.live[id]; running && a.Engine != "copilot" {
		m.writeLocked(process, map[string]any{"type": "control_request", "request_id": newID(),
			"request": map[string]any{"subtype": "set_permission_mode", "mode": mode}})
	}
	m.touchLocked(a)
	return nil
}

// AskSettings is the --settings JSON that makes Claude ask for rules every
// time, or "" for none.
func AskSettings(rules []string) string {
	if len(rules) == 0 {
		return ""
	}
	body, _ := json.Marshal(map[string]any{"permissions": map[string]any{"ask": rules}})
	return string(body)
}

// AskFor moves rules from an agent's deny list to the ones Claude asks you
// for, so an older question agent asks instead of failing. A running
// process is closed to pick them up on its next prompt.
func (m *Manager) AskFor(id string, rules []string) {
	m.mu.Lock()
	a, err := m.getLocked(id)
	if err != nil || a.NoTools || slices.Equal(a.AskTools, rules) {
		m.mu.Unlock()
		return
	}
	a.DisallowedTools = slices.DeleteFunc(a.DisallowedTools, func(rule string) bool { return slices.Contains(rules, rule) })
	if len(a.DisallowedTools) == 0 {
		a.DisallowedTools = nil
	}
	a.AskTools = rules
	m.touchLocked(a)
	m.mu.Unlock()
	m.close(id)
}

// ResumeScheduled resumes an agent parked after a Claude usage limit.
func (m *Manager) ResumeScheduled(id, text string) (*Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.getLocked(id)
	if err != nil {
		return nil, err
	}
	if !a.UsageLimited || a.Worktree == nil || a.Status != Failed {
		return nil, httpErr(409, "agent is not parked for a Claude usage limit")
	}
	if strings.TrimSpace(text) == "" {
		return nil, httpErr(400, "`text` must be non-empty")
	}
	if err := m.ensureCapacityLocked(); err != nil {
		return nil, err
	}
	a.UsageLimited = false
	return a, m.beginLocked(a, strings.TrimSpace(text), true, nil, false)
}

// Handoff carries a stopped agent on in the other CLI, same id and folder.
func (m *Manager) Handoff(id, note, to string) (*Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.getLocked(id)
	if err != nil {
		return nil, err
	}
	if a.Herdr != nil {
		return nil, httpErr(409, "this agent runs in a herdr pane: carry it on there")
	}
	if a.Opencode != nil {
		return nil, httpErr(409, "this agent runs in OpenCode: carry it on there")
	}
	from := engineOf(a)
	if to == "" {
		to = map[string]string{"claude": "copilot", "copilot": "claude"}[from]
	}
	switch {
	case !slices.Contains(Engines, to):
		return nil, httpErr(400, "`to` must be one of %s", strings.Join(Engines, ", "))
	case to == "copilot" && !m.CopilotOn():
		return nil, httpErr(409, "Copilot is off here (COPILOT_BIN=off)")
	case to == "claude" && !m.ClaudeOn():
		return nil, httpErr(409, "Claude is off here (CLAUDE_BIN=off)")
	case to == from:
		return nil, httpErr(409, "this agent already runs on %s", engineNames[from])
	case a.NoTools:
		return nil, httpErr(409, "an agent without tools stays on Claude")
	case running(a.Status) && a.Status != Waiting:
		return nil, httpErr(409, "agent is %s; stop it or wait for the turn to end", a.Status)
	case !exists(a.Cwd):
		return nil, httpErr(410, "its folder %s is gone (the worktree was removed), so it cannot be handed over", a.Cwd)
	}
	text := HandoffPrompt(a, from, to, note)
	if process, ok := m.live[id]; ok {
		process.detached = true
		delete(m.live, id)
		_ = process.stdin.Close()
	}
	if err := m.ensureCapacityLocked(); err != nil {
		return nil, err
	}
	a.Engine = ""
	if to == "copilot" {
		a.Engine = "copilot"
	}
	a.UsageLimited, a.LoginExpired, a.Model = false, false, ""
	a.addLog(LogEntry{At: m.ms(), Kind: "exit", Text: "handed over from " + engineNames[from] + " to " + engineNames[to]})
	return a, m.beginLocked(a, text, a.ClaudeSession, nil, true)
}

// Rename relabels an agent.
func (m *Manager) Rename(id, label string) (*Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.getLocked(id)
	if err != nil {
		return nil, err
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return nil, httpErr(400, "`label` must be a non-empty string")
	}
	a.Label = string([]rune(label)[:min(60, len([]rune(label)))])
	m.touchLocked(a)
	return a, nil
}

// Answer allows or denies a pending tool call.
func (m *Manager) Answer(id, requestID string, allow bool, message string) (*Agent, error) {
	m.mu.Lock()
	a, err := m.getLocked(id)
	if err == nil && a.Herdr != nil {
		m.mu.Unlock()
		if m.herdr == nil {
			return nil, httpErr(503, "this agent runs in herdr, and herdr is off here")
		}
		return m.answerHerdr(id, requestID, allow, message)
	}
	if err == nil && a.Opencode != nil {
		m.mu.Unlock()
		return m.answerOpencode(id, requestID, allow)
	}
	defer m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	process := m.live[id]
	index := slices.IndexFunc(a.Pending, func(p Pending) bool { return p.RequestID == requestID })
	if index < 0 || process == nil {
		return nil, httpErr(404, "no pending permission %s", requestID)
	}
	pending := a.Pending[index]
	if allow && pending.ToolName == AskTool {
		return nil, httpErr(400, "it asks you a question: send `answers` or `reply`, not a yes")
	}
	var response map[string]any
	if allow {
		response = map[string]any{"behavior": "allow", "updatedInput": pending.Input, "toolUseID": pending.ToolUseID}
	} else {
		if message == "" {
			message = "The user denied this."
		}
		response = map[string]any{"behavior": "deny", "message": message, "toolUseID": pending.ToolUseID}
	}
	m.writeLocked(process, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": requestID, "response": response}})
	a.Pending = slices.Delete(a.Pending, index, index+1)
	if len(a.Pending) == 0 {
		a.Status = Working
	}
	verb := "denied"
	if allow {
		verb = "allowed"
	}
	a.addLog(LogEntry{At: m.ms(), Kind: "permission", Text: verb + ": " + pending.Summary})
	m.touchLocked(a)
	return a, nil
}

// AnswerQuestion answers the questions an agent asks with AskUserQuestion:
// answers by question, or a reply read as them (see AnswersFrom).
func (m *Manager) AnswerQuestion(id, requestID string, answers map[string]string, reply string) (*Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.getLocked(id)
	if err != nil {
		return nil, err
	}
	process := m.live[id]
	index := slices.IndexFunc(a.Pending, func(p Pending) bool { return p.RequestID == requestID })
	if index < 0 || process == nil {
		return nil, httpErr(404, "no pending question %s", requestID)
	}
	pending := a.Pending[index]
	if pending.ToolName != AskTool {
		return nil, httpErr(400, "it waits on %s, not a question: allow or deny it", pending.Summary)
	}
	if len(answers) == 0 {
		if strings.TrimSpace(reply) == "" {
			return nil, httpErr(400, "send `answers` or `reply`")
		}
		answers = AnswersFrom(pending.Questions, reply)
	}
	response := map[string]any{"behavior": "allow", "updatedInput": withAnswers(pending.Input, answers), "toolUseID": pending.ToolUseID}
	m.writeLocked(process, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": requestID, "response": response}})
	a.Pending = slices.Delete(a.Pending, index, index+1)
	if len(a.Pending) == 0 {
		a.Status = Working
	}
	var said []string
	for _, q := range pending.Questions {
		if answer, ok := answers[q.Question]; ok {
			said = append(said, answer)
		}
	}
	a.addLog(LogEntry{At: m.ms(), Kind: "permission", Text: "answered: " + Clip(strings.Join(said, "; "), 200)})
	m.touchLocked(a)
	return a, nil
}

// Abort stops an agent's process.
func (m *Manager) Abort(id string) (*Agent, error) {
	m.mu.Lock()
	a, err := m.getLocked(id)
	if err == nil && a.Herdr != nil {
		m.mu.Unlock()
		if m.herdr == nil {
			return nil, httpErr(503, "this agent runs in herdr, and herdr is off here")
		}
		return m.abortHerdr(id)
	}
	defer m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if a.Opencode != nil {
		if busy(a.Status) {
			m.abortOpencodeLocked(a)
		}
		return a, nil
	}
	if process, ok := m.live[id]; ok {
		process.aborted = true
		_ = process.command.Process.Signal(syscall.SIGTERM)
	}
	return a, nil
}

// killedBySignal is whether a process ended on SIGTERM, SIGINT or SIGHUP,
// directly or as the 128+n exit code a CLI that catches the signal uses.
func killedBySignal(err error) bool {
	exit, ok := err.(*exec.ExitError)
	if !ok {
		return false
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		switch status.Signal() {
		case syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP:
			return true
		}
	}
	code := exit.ExitCode()
	return code == 128+int(syscall.SIGTERM) || code == 128+int(syscall.SIGINT) || code == 128+int(syscall.SIGHUP)
}

// Dismiss forgets a finished agent: off every list, its screenshots deleted,
// and its worktree and branch removed when they hold no work. Refused while it
// runs, or while its branch holds work that has not merged.
func (m *Manager) Dismiss(id string) (string, error) {
	m.mu.Lock()
	a, err := m.getLocked(id)
	if err != nil {
		m.mu.Unlock()
		return "", err
	}
	if running(a.Status) || m.live[id] != nil {
		m.mu.Unlock()
		return "", httpErr(409, "the agent is still running: stop it first")
	}
	if w := a.Worktree; w != nil && (exists(w.Path) || w.branchExists()) {
		if !w.IsEmpty() && !w.IsLanded() {
			m.mu.Unlock()
			return "", httpErr(409, "its branch %s holds work that has not merged: merge it or remove the worktree first", w.Branch)
		}
		for _, other := range m.agents {
			if other.ID != id && running(other.Status) && (other.Cwd == w.Path || strings.HasPrefix(other.Cwd, w.Path+string(filepath.Separator))) {
				m.mu.Unlock()
				return "", httpErr(409, "another agent, %s, is still working in its worktree", other.Label)
			}
		}
		if _, err := w.Remove(false); err != nil {
			m.mu.Unlock()
			return "", err
		}
	}
	delete(m.agents, id)
	delete(m.checks, id)
	m.mu.Unlock()
	_ = os.RemoveAll(m.shotDir(id))
	m.Save()
	return a.Label, nil
}

// CloseOldestIdle makes room: closes the waiting agent quiet the longest and
// returns once its process is gone. Its session stays resumable. Refuses
// when none waits: every slot is at work.
func (m *Manager) CloseOldestIdle() (*Agent, error) {
	m.mu.Lock()
	var oldest *Agent
	for id := range m.live {
		if a := m.agents[id]; a != nil && a.Status == Waiting && (oldest == nil || a.LastActivity < oldest.LastActivity) {
			oldest = a
		}
	}
	m.mu.Unlock()
	if oldest == nil {
		return nil, httpErr(409, "no idle agent to close; every running agent is at work")
	}
	m.close(oldest.ID)
	return oldest, nil
}

// ReapIdle closes processes idle past the idle time; a follow-up resumes them.
func (m *Manager) ReapIdle() {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := m.now().Add(-m.options.Idle).UnixMilli()
	for id, process := range m.live {
		if a := m.agents[id]; a != nil && a.Status == Waiting && a.LastActivity < cutoff {
			_ = process.stdin.Close()
		}
	}
}

// close ends an agent's process gracefully: stdin closed, SIGTERM after 5 s.
func (m *Manager) close(id string) {
	m.mu.Lock()
	process := m.live[id]
	m.mu.Unlock()
	if process == nil {
		return
	}
	_ = process.stdin.Close()
	select {
	case <-process.done:
	case <-time.After(closeGrace):
		_ = process.command.Process.Signal(syscall.SIGTERM)
		<-process.done
	}
}

// Shutdown stops every process and saves.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.stopping = true
	for _, process := range m.live {
		_ = process.command.Process.Signal(syscall.SIGTERM)
	}
	m.mu.Unlock()
	m.Save()
}

// --- after a turn: screenshots and checks ------------------------------------------

func (m *Manager) shotDir(id string) string {
	return filepath.Join(filepath.Dir(m.options.StatePath), "screenshots", id)
}

// ScreenshotModel is the model the screenshot agent runs on: taking pictures needs no Opus.
const ScreenshotModel = "sonnet"

// shotsSince is whether dir holds a picture saved at or after the unix time since.
func shotsSince(dir string, since int64) bool {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && strings.HasSuffix(entry.Name(), ".png") && since > 0 && info.ModTime().Unix() >= since {
			return true
		}
	}
	return false
}

// turnStart is when the agent's last turn was asked for, in unix seconds:
// its last prompt in the log, 0 when the log no longer holds one.
func turnStart(a *Agent) int64 {
	for i := len(a.Log) - 1; i >= 0; i-- {
		if a.Log[i].Kind == "prompt" {
			return a.Log[i].At / 1000
		}
	}
	return 0
}

// photographLocked starts an agent that photographs a branch's visible
// changes, once per new commit.
func (m *Manager) photographLocked(a *Agent) {
	w := a.Worktree
	// The photographer is a Claude agent whatever the part ran on, so a Copilot or OpenCode part gets pictures too.
	if w == nil || a.ScreenshotFor != "" || !m.ClaudeOn() || !exists(w.Path) {
		return
	}
	head := w.Head()
	if head == a.ScreenshotHead || !w.HasUnmergedCommits() {
		return
	}
	dir := m.shotDir(a.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	a.ScreenshotHead = head
	// Pictures the part saved this turn are of this commit, though it commits after taking them.
	since := w.HeadTime()
	if started := turnStart(a); started > 0 && started < since {
		since = started
	}
	if shotsSince(dir, since) {
		return // the part took its own pictures of this commit
	}
	task := a.Task
	if task == "" {
		task = a.Label
	}
	started, err := m.startLocked(StartRequest{Cwd: w.Path, Label: Clip("screenshots: "+a.Label, 60), Prompt: ScreenshotPrompt(w.Branch, w.Base, dir, task),
		Model: ScreenshotModel, PermissionMode: "auto", NoRemote: true, AllowedTools: []string{"Write(/" + dir + "/**)", "Read(/" + dir + "/**)"},
		DisallowedTools: []string{"Edit", "Bash(git commit:*)", "Bash(git add:*)", "Bash(git push:*)", "Bash(git checkout:*)", "Bash(git reset:*)"}})
	if err != nil {
		m.logf("no screenshot agent for %s: %v", a.ID, err)
		return
	}
	started.ScreenshotFor = a.ID
}

// maxShotTries is how many times a screenshot agent is sent back for pictures.
const maxShotTries = 2

// insistOnShotsLocked sends a screenshot agent back to work when its turn ended
// with no pictures although the branch changed something that shows on screen.
func (m *Manager) insistOnShotsLocked(a *Agent) {
	w := a.Worktree
	if a.ScreenshotFor == "" || a.ShotTries >= maxShotTries || w == nil || !exists(w.Path) {
		return
	}
	shots := ListScreenshots(m.shotDir(a.ScreenshotFor), a.ScreenshotFor)
	if missing := MissingBefore(shots); len(missing) > 0 {
		a.ShotTries++
		m.sendLocked(a, InsistBeforePrompt(m.shotDir(a.ScreenshotFor), missing), nil)
		return
	}
	for _, shot := range shots {
		if !shot.Before {
			return
		}
	}
	var paths []string
	for _, file := range w.numstat(w.Base + "...HEAD") {
		paths = append(paths, file.Path)
	}
	if !ShowsOnScreen(paths) {
		return
	}
	a.ShotTries++
	m.sendLocked(a, InsistShotsPrompt(m.shotDir(a.ScreenshotFor)), nil)
}

// RetakeScreenshots starts again the screenshot agents a restart stopped.
func (m *Manager) RetakeScreenshots() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.retake {
		if a := m.agents[id]; a != nil && !busy(a.Status) {
			a.ScreenshotHead = ""
			m.photographLocked(a)
		}
	}
	m.retake = nil
}

// followThroughLocked runs the branch's tests when a turn ends with a new commit.
func (m *Manager) followThroughLocked(a *Agent) {
	w := a.Worktree
	if w == nil || a.ScreenshotFor != "" || !exists(w.Path) {
		return
	}
	if head := w.Head(); (a.Check != nil && a.Check.Head == head) || !w.HasUnmergedCommits() {
		return
	}
	m.startChecksLocked(a, "script", "", false)
}

// Checks is the last result of each kind of check run for an agent.
func (m *Manager) Checks(id string) (map[string]CheckResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.getLocked(id); err != nil {
		return nil, err
	}
	results := map[string]CheckResult{}
	for kind, result := range m.checks[id] {
		results[kind] = result
	}
	return results, nil
}

// StartChecks runs a check, or returns this commit's result.
func (m *Manager) StartChecks(id, kind, script string, force bool) (CheckResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.getLocked(id)
	if err != nil {
		return CheckResult{}, err
	}
	if a.Worktree == nil {
		return CheckResult{}, httpErr(400, "this agent did not work in a worktree, so there is no branch to review")
	}
	if busy(a.Status) {
		return CheckResult{}, httpErr(409, "agent is %s; wait for it to finish", a.Status)
	}
	return m.startChecksLocked(a, kind, script, force), nil
}

func (m *Manager) startChecksLocked(a *Agent, kind, script string, force bool) CheckResult {
	if kind == "script" && script == "" {
		script = "test"
	}
	results := m.checks[a.ID]
	if results == nil {
		results = map[string]CheckResult{}
		m.checks[a.ID] = results
	}
	if last, ok := results[kind]; ok && !force && (last.Status == "running" || (last.Head == a.Worktree.Head() && last.Script == script && last.Status != "unavailable")) {
		return last
	}
	id := a.ID
	started := RunCheck(a.Worktree, kind, script, func(result CheckResult) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.checks[id][kind] = result
		m.noteCheckLocked(id, result)
	})
	results[kind] = started
	m.noteCheckLocked(id, started)
	return started
}

func (m *Manager) noteCheckLocked(id string, result CheckResult) {
	a := m.agents[id]
	if a == nil || result.Kind != "script" || result.Script != "test" || result.Status == "unavailable" {
		return
	}
	output := result.Output
	a.Check = &CheckSummary{Status: result.Status, Head: result.Head, Command: result.Command, ExitCode: result.ExitCode, At: m.ms(), Output: output[max(0, len(output)-checkOutputKept):]}
	m.touchLocked(a)
}

// --- review, merge, publish ----------------------------------------------------------

func (m *Manager) withWorktree(id string, changes bool, step func(a *Agent) (any, error)) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.getLocked(id)
	if err != nil {
		return nil, err
	}
	if a.Worktree == nil {
		return nil, httpErr(400, "this agent did not work in a worktree, so there is no branch to review")
	}
	if changes && busy(a.Status) {
		return nil, httpErr(409, "agent is %s; wait for it to finish", a.Status)
	}
	a.Worktree.Retarget()
	result, err := step(a)
	if changes {
		forgetFacts()
	}
	if review, ok := err.(*ReviewError); ok {
		return nil, httpErr(409, "%s", review.Message)
	}
	return result, err
}

// Review is an agent's branch, with its screenshots. It reads git without
// the manager's lock, on a copy of the worktree, so a review neither waits
// for other agents' calls nor holds them up.
func (m *Manager) Review(id, commit string) (any, error) {
	m.mu.Lock()
	a, err := m.getLocked(id)
	if err == nil && a.Worktree == nil {
		err = httpErr(400, "this agent did not work in a worktree, so there is no branch to review")
	}
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	w := *a.Worktree
	m.mu.Unlock()
	was := w.Base
	w.Base = landingOf(w).base
	// First, so a pull request merged on GitHub is pulled before the branch is read.
	pr, _ := w.FollowPullRequest()
	review, err := w.ReviewOf(commit)
	if reviewErr, ok := err.(*ReviewError); ok {
		return nil, httpErr(409, "%s", reviewErr.Message)
	}
	if err != nil {
		return nil, err
	}
	review.Screenshots = ListScreenshots(m.shotDir(id), id)
	review.PullRequest = pr
	m.mu.Lock()
	defer m.mu.Unlock()
	if a.Worktree != nil && a.Worktree.Base == was {
		a.Worktree.Base = w.Base
	}
	if a.Worktree != nil && w.PRHead != "" && a.Worktree.PRHead != w.PRHead {
		a.Worktree.PRHead = w.PRHead
		m.touchLocked(a)
		forgetFacts()
	}
	if review.Merged && a.MergedAt == 0 && pr != nil && pr.State == "merged" {
		a.MergedAt = m.ms()
		m.touchLocked(a)
		forgetFacts()
	}
	review.describe(a)
	return review, nil
}

// Screenshots is an agent's pictures, kept until the agent is dismissed: read
// even once its worktree is gone, which its review is not.
func (m *Manager) Screenshots(id string) ([]Screenshot, error) {
	if _, err := m.Get(id); err != nil {
		return nil, err
	}
	return ListScreenshots(m.shotDir(id), id), nil
}

// Screenshot is one of an agent's pictures.
func (m *Manager) Screenshot(id, name string) ([]byte, string, error) {
	if _, err := m.Get(id); err != nil {
		return nil, "", err
	}
	data, kind, ok := ReadScreenshot(m.shotDir(id), name)
	if !ok {
		return nil, "", httpErr(404, "no screenshot %s", name)
	}
	return data, kind, nil
}

// Merge merges an agent's branch into the branch it was cut from.
func (m *Manager) Merge(id string) (string, error) {
	done, err := m.withWorktree(id, true, func(a *Agent) (any, error) {
		done, err := a.Worktree.Merge()
		if err == nil {
			a.MergedAt = m.ms()
			m.touchLocked(a)
		}
		return done, err
	})
	if err != nil {
		return "", err
	}
	return done.(string), nil
}

// PullRequest pushes an agent's branch and opens a pull request. text gives
// its goal's title, and a body that closes the goal's GitHub issue in the
// same repo.
func (m *Manager) PullRequest(id string, text func(path string) PRText) (map[string]string, error) {
	result, err := m.withWorktree(id, true, func(a *Agent) (any, error) {
		var says PRText
		if text != nil {
			says = text(a.Worktree.Repo)
		}
		url, done, err := a.Worktree.PullRequest(says)
		return map[string]string{"url": url, "done": done}, err
	})
	if err != nil {
		return nil, err
	}
	return result.(map[string]string), nil
}

// PushBase pushes the branch an agent's work merged into.
func (m *Manager) PushBase(id string) (string, error) {
	done, err := m.withWorktree(id, false, func(a *Agent) (any, error) { return a.Worktree.PushBase() })
	forgetFacts() // the remote's base moved: a branch may count as merged now
	if err != nil {
		return "", err
	}
	return done.(string), nil
}

// RemoveWorktree removes an agent's worktree, and its branch once merged.
func (m *Manager) RemoveWorktree(id string, force bool) (string, error) {
	done, err := m.withWorktree(id, true, func(a *Agent) (any, error) { return a.Worktree.Remove(force) })
	if err != nil {
		return "", err
	}
	return done.(string), nil
}

// RemoveIfEmpty removes an agent's worktree and branch when the branch holds
// no work; false, and nothing touched, when it does, when its work already
// merged (the branch then matches its base but did change something), or
// the agent is busy.
func (m *Manager) RemoveIfEmpty(id string) (bool, error) {
	removed, err := m.withWorktree(id, true, func(a *Agent) (any, error) {
		if a.Worktree.Merged != nil || !a.Worktree.IsEmpty() {
			return false, nil
		}
		_, err := a.Worktree.Remove(false)
		return err == nil, err
	})
	if err != nil {
		return false, err
	}
	return removed.(bool), nil
}

// FixConflicts asks an agent to rebase its branch and resolve the conflicts.
func (m *Manager) FixConflicts(id string) (*Agent, error) {
	text, err := m.withWorktree(id, true, func(a *Agent) (any, error) {
		conflicts, err := a.Worktree.ConflictsToFix()
		if err != nil {
			return nil, err
		}
		var denied []string
		for _, rule := range a.DisallowedTools {
			if !strings.HasPrefix(rule, "Bash(git rebase") {
				denied = append(denied, rule)
			}
		}
		a.DisallowedTools = denied
		if !slices.Contains(a.AllowedTools, rebaseRule) {
			a.AllowedTools = append(a.AllowedTools, rebaseRule)
		}
		return RebasePrompt(a.Worktree, conflicts), nil
	})
	if err != nil {
		return nil, err
	}
	m.close(id)
	return m.Prompt(id, text.(string), nil, false)
}

// MoveOnto rebases an agent's own commits onto onto ("" for the branch the
// checkout is on). On a conflict the agent is asked to finish it, and
// agentAsked says so.
func (m *Manager) MoveOnto(id, onto string) (map[string]any, error) {
	var prompt string
	result, err := m.withWorktree(id, true, func(a *Agent) (any, error) {
		cutFrom, oldBase := a.Worktree.BaseCommit, a.Worktree.Base
		done, conflicts, err := a.Worktree.MoveOnto(onto)
		if err != nil {
			return nil, err
		}
		m.touchLocked(a)
		if len(conflicts) == 0 {
			return map[string]any{"done": done, "agentAsked": false}, nil
		}
		var denied []string
		for _, rule := range a.DisallowedTools {
			if !strings.HasPrefix(rule, "Bash(git rebase") {
				denied = append(denied, rule)
			}
		}
		a.DisallowedTools = denied
		if !slices.Contains(a.AllowedTools, rebaseRule) {
			a.AllowedTools = append(a.AllowedTools, rebaseRule)
		}
		prompt = MoveOntoPrompt(a.Worktree, cutFrom, oldBase, conflicts)
		return map[string]any{
			"done":       fmt.Sprintf("moving onto %s conflicts in %s; asked the agent to resolve it", a.Worktree.Base, strings.Join(conflicts, ", ")),
			"agentAsked": true,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	if prompt != "" {
		m.close(id)
		if _, err := m.Prompt(id, prompt, nil, false); err != nil {
			return nil, err
		}
	}
	return result.(map[string]any), nil
}

// --- worktrees no agent owns -------------------------------------------------------

// Worktrees is every worktree, with the agent working in it.
func (m *Manager) Worktrees() []ListedWorktree {
	m.mu.Lock()
	owners := map[string]*Agent{}
	for _, a := range m.agents {
		if a.Worktree != nil {
			owners[a.Worktree.Path] = a
		}
	}
	m.mu.Unlock()
	list := onePerPath(ListWorktrees(m.roots[0]), owners)
	for i := range list {
		if owner := owners[list[i].Path]; owner != nil {
			list[i].Agent = &struct {
				ID     string `json:"id"`
				Label  string `json:"label"`
				Status string `json:"status"`
			}{owner.ID, owner.Label, owner.Status}
		}
	}
	return list
}

// onePerPath keeps one entry per worktree path. Every checkout of a repo
// lists all of its worktrees, each measured against its own branch, so one
// path can come back several times with different bases. The one kept is
// from the repo its agent was started in, else from the repo's main
// checkout, else the first.
func onePerPath(list []ListedWorktree, owners map[string]*Agent) []ListedWorktree {
	better := func(a, b ListedWorktree) bool {
		if owner := owners[a.Path]; owner != nil {
			if mine, theirs := a.Repo == owner.Worktree.Repo, b.Repo == owner.Worktree.Repo; mine != theirs {
				return mine
			}
		}
		return !a.linked && b.linked
	}
	at := map[string]int{}
	out := []ListedWorktree{}
	for _, w := range list {
		if i, seen := at[w.Path]; seen {
			if better(w, out[i]) {
				out[i] = w
			}
			continue
		}
		at[w.Path] = len(out)
		out = append(out, w)
	}
	return out
}

// OnUnowned reviews, merges, removes, publishes or moves a worktree no agent owns.
func (m *Manager) OnUnowned(path, step, commit string, force bool) (any, error) {
	var listed *ListedWorktree
	for _, w := range m.Worktrees() {
		if w.Path == path {
			listed = &w
			break
		}
	}
	switch {
	case listed == nil:
		return nil, httpErr(404, "no worktree at %s", path)
	case listed.Agent != nil:
		return nil, httpErr(409, "agent %s works there; use its own routes", listed.Agent.ID)
	case listed.Branch == "":
		return nil, httpErr(400, "that worktree has no branch checked out")
	}
	if (listed.Checkout && (step == "merge" || step == "remove")) || (!listed.Checkout && step == "move") {
		if listed.Checkout {
			return nil, httpErr(409, "%s is checked out in %s itself; move it to a worktree first", listed.Branch, listed.Repo)
		}
		return nil, httpErr(409, "that is a worktree already")
	}
	w := &Worktree{Repo: listed.Repo, Path: listed.Path, Branch: listed.Branch, Base: listed.Base, BaseCommit: CutFrom(listed.Repo, listed.Branch, listed.Base)}
	var result any
	var err error
	switch step {
	case "review":
		var review *Review
		pr, _ := w.FollowPullRequest()
		if review, err = w.ReviewOf(commit); err == nil {
			review.PullRequest = pr
		}
		result = review
	case "merge":
		result, err = w.Merge()
	case "remove":
		result, err = w.Remove(force)
	case "pull-request":
		var url, done string
		url, done, err = w.PullRequest(PRText{})
		result = map[string]string{"url": url, "done": done}
	case "push-base":
		result, err = w.PushBase()
	case "move":
		var moved string
		if moved, err = MoveToWorktree(w.Repo, w.Branch, w.Base, m.worktreesRoot()); err != nil {
			err = &ReviewError{Message: firstLine(err)}
		} else {
			result = fmt.Sprintf("moved %s to %s; %s is back on %s", w.Branch, moved, w.Repo, w.Base)
		}
	}
	if review, ok := err.(*ReviewError); ok {
		return nil, httpErr(409, "%s", review.Message)
	}
	return result, err
}

// --- keeping state ---------------------------------------------------------------------

func (m *Manager) load() {
	data, err := os.ReadFile(m.options.StatePath)
	if err != nil {
		return
	}
	var saved []*Agent
	if json.Unmarshal(data, &saved) != nil {
		return
	}
	for _, a := range saved {
		// An OpenCode session runs on in its server; the "opencode" loop reads it again.
		if running(a.Status) && a.Opencode == nil {
			a.Status, a.Pending, a.Tool = Done, nil, ""
			a.addLog(LogEntry{At: m.ms(), Kind: "exit", Text: "stopped when Sindri restarted"})
			if a.ScreenshotFor != "" {
				m.retake = append(m.retake, a.ScreenshotFor)
			}
		}
		if a.Pending == nil {
			a.Pending = []Pending{}
		}
		m.agents[a.ID] = a
	}
}

// Save writes every agent aside and renames it over the state file.
func (m *Manager) Save() {
	m.mu.Lock()
	list := m.listLocked()
	trimmed := make([]Agent, len(list))
	for i, a := range list {
		trimmed[i] = *a
		trimmed[i].Log = a.Log[max(0, len(a.Log)-persistedLog):]
	}
	data, err := json.MarshalIndent(trimmed, "", " ")
	m.mu.Unlock()
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(m.options.StatePath), 0o700); err != nil {
		m.logf("could not save the agents: %v", err)
		return
	}
	temp := m.options.StatePath + ".tmp"
	if err := os.WriteFile(temp, data, 0o600); err == nil {
		_ = os.Rename(temp, m.options.StatePath)
	}
}

// --- what the API shows ------------------------------------------------------------------

// PlacedBranch is a branch an agent made, with where it is and whether merged.
type PlacedBranch struct {
	Repo    string `json:"repo"`
	Project string `json:"project"`
	Branch  string `json:"branch"`
	Path    string `json:"path,omitempty"`
	Merged  bool   `json:"merged"`
}

// Summarise is an agent as GET /v1/agents lists it: without its log, task
// and instructions, with whether it asks you something, its last error, and
// where the branches it made are.
func Summarise(a *Agent) map[string]any {
	var fields map[string]any
	// What is left out is not copied: an agent's log is most of its size.
	shallow := *a
	shallow.Log, shallow.AppendSystemPrompt, shallow.Result, shallow.Task, shallow.Branches = nil, "", "", "", nil
	data, _ := json.Marshal(&shallow)
	_ = json.Unmarshal(data, &fields)
	for _, hidden := range []string{"log", "appendSystemPrompt", "result", "task", "branches"} {
		delete(fields, hidden)
	}
	if a.Check != nil {
		check, _ := fields["check"].(map[string]any)
		delete(check, "output")
	}
	fields["asksYou"] = a.AsksForReply()
	fields["resumable"] = busy(a.Status) || exists(a.Cwd)
	for i := len(a.Log) - 1; i >= 0; i-- {
		if a.Log[i].Kind == "error" {
			fields["lastError"] = a.Log[i].Text
			break
		}
	}
	if a.Worktree != nil {
		land := landingOf(*a.Worktree)
		a.Worktree.Base = land.base
		if land.landed {
			fields["merged"] = true
		}
	}
	var placed []PlacedBranch
	for _, b := range a.Branches {
		if place := placingOf(b.Repo, b.Branch); place.ok {
			placed = append(placed, PlacedBranch{Repo: b.Repo, Project: filepath.Base(b.Repo), Branch: b.Branch, Path: place.path, Merged: place.merged})
		}
	}
	if len(placed) > 0 {
		fields["branches"] = placed
	}
	pending := []map[string]any{}
	for _, p := range a.Pending {
		pending = append(pending, map[string]any{"requestId": p.RequestID, "toolName": p.ToolName, "summary": p.Summary, "at": p.At})
	}
	fields["pending"] = pending
	return fields
}

// ClaudeOn is whether Claude Code is turned on here: CLAUDE_BIN=off turns it
// off, so no agent starts, resumes or carries on in it, herdr's included.
func (m *Manager) ClaudeOn() bool {
	return m.options.ClaudeBin != "off"
}

// RemoteControlOn says whether Claude started here joins Remote Control (SINDRI_REMOTE_CONTROL).
func (m *Manager) RemoteControlOn() bool {
	return m.options.RemoteControl
}

// WithRemoteControl puts --remote-control first in an interactive Claude's
// arguments, so a session started in herdr (a start, a resume, one from
// another device) can be followed and typed into from claude.ai and the
// Claude app, whatever that machine's /config says. First, because its name
// is optional: before a prompt it would take the prompt as the session's name.
func WithRemoteControl(args []string) []string {
	return append([]string{"--remote-control"}, args...)
}

// CopilotOn is whether GitHub Copilot CLI is turned on here: COPILOT_BIN=off
// turns it off, so no agent starts or carries on in it.
func (m *Manager) CopilotOn() bool {
	return m.options.CopilotBin != "off"
}

// EnginesOn is the engines new agents may run on here.
func (m *Manager) EnginesOn() []string {
	var on []string
	for _, engine := range Engines {
		if (engine != "copilot" || m.CopilotOn()) && (engine != "claude" || m.ClaudeOn()) {
			on = append(on, engine)
		}
	}
	return on
}

// worktreeGone is whether an idle agent's worktree was removed, or left as a
// folder without its .git, so its next prompt makes it again.
func (m *Manager) worktreeGone(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.agents[id]
	return a != nil && a.Worktree != nil && !busy(a.Status) && !a.Worktree.Usable()
}
