package sindri

// Shipping a goal: every branch of it becomes a GitHub pull request, Sindri
// watches CI and reviews, sends what fails back to the part's agent (at most
// MaxRounds times), and once every pull request is green and approved merges
// them all, with a merge commit. All or nothing: none merges until every one
// is ready.
//
// When a part's agent runs on Claude Code and Claude's own /ship is known to
// work here, the watching and fixing is Claude's: Sindri opens an interactive
// Claude in a herdr pane, in the part's worktree, and types /ship <pull
// request> into it, because /ship only starts from a typed line (never from
// claude -p or stream-json). Claude's /ship never merges, so the merge is
// always Sindri's, through the same gate.
//
// "Known to work" is a probe and an allowlist. The probe: herdr answers,
// Claude Code is at least NativeShipMin, CLAUDE_CODE_DISABLE_SHIP is unset
// and the pane does not run in bypassPermissions, where /ship refuses. A
// version on the allowlist (nativeVersions) goes native at once. With native
// "auto", a version that passes the probe and is on neither list is tried
// once: if Claude answers "Nothing started" the version goes on nativeBroken
// and the part falls back to Sindri's own flow; otherwise it goes on the
// allowlist. "allowlist" never tries; "off" never goes native.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"yggdrasil/internal/part"
	"yggdrasil/internal/tell"
)

const shipSchema = `
CREATE TABLE IF NOT EXISTS goal_ships (
	goal_id INTEGER PRIMARY KEY,
	data TEXT NOT NULL
);
`

// NativeShipMin is the first Claude Code whose /ship Sindri will try.
const NativeShipMin = "2.1.331"

// Ship states.
const (
	ShipShipping = "shipping"          // pull requests open; CI, reviews or fixes under way
	ShipApproval = "awaiting-approval" // every pull request is green; one still needs an approval
	ShipShipped  = "shipped"           // every pull request merged
	ShipNeedsYou = "needs-you"         // out of fix rounds, a conflict, a closed pull request or a failed merge
	ShipStopped  = "stopped"           // you stopped it; the pull requests stay open
)

// shipLabel is how the morning report says a ship's state.
var shipLabel = map[string]string{ShipShipping: "shipping", ShipApproval: "awaiting approval", ShipShipped: "shipped",
	ShipNeedsYou: "shipping needs you", ShipStopped: "shipping stopped"}

func shipActive(state string) bool {
	return state == ShipShipping || state == ShipApproval
}

// Ship is a goal being shipped.
type Ship struct {
	GoalID    int64  `json:"goalId"`
	State     string `json:"state"`
	By        string `json:"by"` // you, night
	StartedAt int64  `json:"startedAt"`
	UpdatedAt int64  `json:"updatedAt"`
	// Note says why it needs you, or what happened last.
	Note  string     `json:"note,omitempty"`
	Parts []ShipPart `json:"parts"`
}

// ShipPart is one repo's pull request.
type ShipPart struct {
	Repo  string `json:"repo"`
	Agent string `json:"agent"`
	URL   string `json:"url,omitempty"`
	// Mode is sindri (Sindri watches and asks the agent to fix) or native (Claude's /ship does).
	Mode string `json:"mode"`
	// CI is pending, failing or passing; Review is approved, changes-requested or waiting.
	CI        string `json:"ci,omitempty"`
	Review    string `json:"review,omitempty"`
	Conflicts bool   `json:"conflicts,omitempty"`
	Merged    bool   `json:"merged,omitempty"`
	// Rounds is how many times its failures went back for a fix.
	Rounds int `json:"rounds"`
	// Fixing is set while its agent works on a fix.
	Fixing bool   `json:"fixing,omitempty"`
	Error  string `json:"error,omitempty"`

	// ApprovedSHA is the head you approved through Sindri: GitHub never lets
	// you approve a pull request opened under your own login. A new push needs a new approval.
	ApprovedSHA string `json:"approvedSha,omitempty"`

	HeadSHA  string `json:"headSha,omitempty"`
	FixedSHA string `json:"fixedSha,omitempty"` // the head the last fix was asked for
	AskedAt  int64  `json:"askedAt,omitempty"`
	ReadySHA string `json:"readySha,omitempty"` // the head seen ready on the last pass

	// Native: the herdr pane running Claude's /ship, and how far it got: opened, sent, watching, refused.
	NativeVersion string `json:"nativeVersion,omitempty"`
	NativeState   string `json:"nativeState,omitempty"`
	NativePane    string `json:"nativePane,omitempty"`
	NativeAt      int64  `json:"nativeAt,omitempty"`
}

// ShipSettings are how shipping goes.
type ShipSettings struct {
	// MaxRounds is how many fixes a pull request gets before it needs you.
	MaxRounds int `json:"maxRounds"`
	// Night ships the night shift's goals once their parts are done.
	Night bool `json:"night"`
	// Native is auto, allowlist or off.
	Native string `json:"native"`
	// NativeVersions are the Claude Code versions whose /ship is known to work here.
	NativeVersions []string `json:"nativeVersions"`
	// NativeBroken are the versions whose /ship refused to start here.
	NativeBroken []string `json:"nativeBroken"`
	// NativePermissionMode is the mode the /ship pane runs in; never bypassPermissions.
	NativePermissionMode string `json:"nativePermissionMode"`
}

var shipNativeModes = []string{"auto", "allowlist", "off"}

// ShipSettings are the settings, with their defaults.
func (w *Work) ShipSettings() ShipSettings {
	s := ShipSettings{MaxRounds: 3, Night: true, Native: "auto", NativePermissionMode: "acceptEdits"}
	w.Store.Setting("ship", &s)
	if s.NativeVersions == nil {
		s.NativeVersions = []string{}
	}
	if s.NativeBroken == nil {
		s.NativeBroken = []string{}
	}
	return s
}

// --- the store -------------------------------------------------------------------------

// Ship is a goal's ship; nil when it never shipped.
func (s *Store) Ship(goal int64) (*Ship, error) {
	var data string
	if err := s.db.QueryRow(`SELECT data FROM goal_ships WHERE goal_id = ?`, goal).Scan(&data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	var ship Ship
	return &ship, json.Unmarshal([]byte(data), &ship)
}

// SaveShip keeps a ship.
func (s *Store) SaveShip(ship *Ship) error {
	ship.UpdatedAt = s.ms()
	data, _ := json.Marshal(ship)
	_, err := s.db.Exec(`INSERT INTO goal_ships (goal_id, data) VALUES (?, ?) ON CONFLICT (goal_id) DO UPDATE SET data = excluded.data`, ship.GoalID, string(data))
	return err
}

// Ships are every ship, active or not.
func (s *Store) Ships() ([]Ship, error) {
	rows, err := s.db.Query(`SELECT data FROM goal_ships ORDER BY goal_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ships []Ship
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var ship Ship
		if json.Unmarshal([]byte(data), &ship) == nil {
			ships = append(ships, ship)
		}
	}
	return ships, rows.Err()
}

// --- GitHub ----------------------------------------------------------------------------

// PRStatus is a pull request as Sindri judges it.
type PRStatus struct {
	State          string // OPEN, MERGED, CLOSED
	HeadSHA        string
	Mergeable      string // MERGEABLE, CONFLICTING, UNKNOWN
	ReviewDecision string // APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED, ""
	Checks         []PRCheck
	Reviews        []PRReview
}

// PRCheck is one check on the head: State is pending, failing or passing.
type PRCheck struct{ Name, State, URL string }

// PRReview is one review.
type PRReview struct{ Author, State, Body string }

// CI is the head's checks together: failing over pending over passing; no checks passes.
func (s PRStatus) CI() string {
	ci := "passing"
	for _, c := range s.Checks {
		switch c.State {
		case "failing":
			return "failing"
		case "pending":
			ci = "pending"
		}
	}
	return ci
}

// latestReviews is each reviewer's newest review that approves or asks for changes.
func (s PRStatus) latestReviews() map[string]string {
	latest := map[string]string{}
	for _, r := range s.Reviews {
		if r.State == "APPROVED" || r.State == "CHANGES_REQUESTED" || r.State == "DISMISSED" {
			latest[r.Author] = r.State
		}
	}
	return latest
}

// Review is approved, changes-requested or waiting. Branch protection's
// decision counts when there is one; without it, the reviewers' newest word.
func (s PRStatus) Review() string {
	switch s.ReviewDecision {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes-requested"
	case "REVIEW_REQUIRED":
		return "waiting"
	}
	latest := s.latestReviews()
	for _, state := range latest {
		if state == "CHANGES_REQUESTED" {
			return "changes-requested"
		}
	}
	for _, state := range latest {
		if state == "APPROVED" {
			return "approved"
		}
	}
	return "waiting"
}

// shipHub is what shipping needs from GitHub; tests replace it.
type shipHub interface {
	// Open pushes an agent's branch and opens its pull request; the URL.
	Open(m *Manager, agent string, text func(path string) PRText) (string, error)
	View(url string) (PRStatus, error)
	Merge(url string) error
	FailedLog(check PRCheck) string
}

type ghHub struct{}

type ghPR struct {
	State          string `json:"state"`
	HeadRefOid     string `json:"headRefOid"`
	Mergeable      string `json:"mergeable"`
	ReviewDecision string `json:"reviewDecision"`
	Rollup         []struct {
		Typename   string `json:"__typename"`
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		DetailsURL string `json:"detailsUrl"`
		Context    string `json:"context"`
		State      string `json:"state"`
		TargetURL  string `json:"targetUrl"`
	} `json:"statusCheckRollup"`
	Reviews []struct {
		Author struct {
			Login string `json:"login"`
		} `json:"author"`
		State string `json:"state"`
		Body  string `json:"body"`
	} `json:"reviews"`
}

// ParsePR reads gh pr view's JSON.
func ParsePR(data []byte) (PRStatus, error) {
	var pr ghPR
	if err := json.Unmarshal(data, &pr); err != nil {
		return PRStatus{}, fmt.Errorf("gh pr view: %w", err)
	}
	status := PRStatus{State: pr.State, HeadSHA: pr.HeadRefOid, Mergeable: pr.Mergeable, ReviewDecision: pr.ReviewDecision}
	for _, c := range pr.Rollup {
		check := PRCheck{Name: c.Name, URL: c.DetailsURL}
		if c.Typename == "StatusContext" {
			check.Name, check.URL = c.Context, c.TargetURL
			switch c.State {
			case "SUCCESS":
				check.State = "passing"
			case "PENDING", "EXPECTED":
				check.State = "pending"
			default:
				check.State = "failing"
			}
		} else {
			switch {
			case c.Status != "" && c.Status != "COMPLETED":
				check.State = "pending"
			case slices.Contains([]string{"SUCCESS", "NEUTRAL", "SKIPPED"}, c.Conclusion):
				check.State = "passing"
			default:
				check.State = "failing"
			}
		}
		status.Checks = append(status.Checks, check)
	}
	for _, r := range pr.Reviews {
		status.Reviews = append(status.Reviews, PRReview{Author: r.Author.Login, State: r.State, Body: r.Body})
	}
	return status, nil
}

func (ghHub) Open(m *Manager, agent string, text func(path string) PRText) (string, error) {
	result, err := m.PullRequest(agent, text)
	if err != nil {
		return "", err
	}
	return result["url"], nil
}

func (ghHub) View(url string) (PRStatus, error) {
	out, err := runGH("pr", "view", url, "--json", "state,headRefOid,mergeable,reviewDecision,statusCheckRollup,reviews")
	if err != nil {
		return PRStatus{}, err
	}
	return ParsePR(out)
}

func (ghHub) Merge(url string) error {
	_, err := runGH("pr", "merge", url, "--merge")
	return err
}

// actionsRun is a GitHub Actions run on github.com itself, anchored so no other host passes.
var actionsRun = regexp.MustCompile(`^https://github\.com/([\w.-]+/[\w.-]+)/actions/runs/(\d+)(?:/|$)`)

// FailedLog is the end of a failed GitHub Actions run's log; "" for anything else.
func (ghHub) FailedLog(check PRCheck) string {
	match := actionsRun.FindStringSubmatch(check.URL)
	if match == nil {
		return ""
	}
	out, err := runGH("run", "view", match[2], "-R", match[1], "--log-failed")
	if err != nil {
		return ""
	}
	return tailLines(string(out), 80)
}

func tailLines(text string, n int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// --- Claude's own /ship ----------------------------------------------------------------

// shipNative runs Claude's /ship in a terminal pane; tests replace it.
type shipNative interface {
	// Version is the Claude Code version here; "" when it can't be read.
	Version() string
	// Up is whether a pane can be opened now.
	Up() bool
	Open(cwd, name, mode string) (pane string, err error)
	Send(pane, text string) error
	Screen(pane string) (string, error)
}

type herdrNative struct {
	m *Manager

	mu      sync.Mutex
	version string
	readAt  time.Time
}

func (h *herdrNative) Version() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if time.Since(h.readAt) < 10*time.Minute {
		return h.version
	}
	h.readAt = time.Now()
	h.version = ""
	if h.m == nil || !h.m.ClaudeOn() {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, h.m.options.ClaudeBin, "--version").Output()
	if err == nil {
		h.version = semverIn.FindString(string(out))
	}
	return h.version
}

func (h *herdrNative) Up() bool {
	if h.m == nil {
		return false
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	return h.m.herdr != nil && h.m.herdrUp
}

func (h *herdrNative) Open(cwd, name, mode string) (string, error) {
	args := []string{}
	if mode != "" {
		args = append(args, "--permission-mode", mode)
	}
	pane, err := h.m.herdr.Start(context.Background(), HerdrStart{Kind: "claude", Cwd: cwd, Name: name, Args: args})
	return pane.PaneID, err
}

func (h *herdrNative) Send(pane, text string) error {
	_, err := h.m.herdr.Prompt(context.Background(), pane, text)
	return err
}

func (h *herdrNative) Screen(pane string) (string, error) {
	return h.m.herdr.Read(context.Background(), pane, 80)
}

var semverIn = regexp.MustCompile(`\d+\.\d+\.\d+`)

// VersionAtLeast compares dotted versions number by number.
func VersionAtLeast(version, min string) bool {
	a, b := strings.Split(version, "."), strings.Split(min, ".")
	for i := range max(len(a), len(b)) {
		var x, y int
		if i < len(a) {
			x, _ = strconv.Atoi(a[i])
		}
		if i < len(b) {
			y, _ = strconv.Atoi(b[i])
		}
		if x != y {
			return x > y
		}
	}
	return true
}

// NativeProbe is whether Claude's /ship would be used for a Claude part now, and why not.
type NativeProbe struct {
	Use     bool   `json:"use"`
	Trial   bool   `json:"trial,omitempty"` // first try of this version: it falls back if /ship refuses
	Version string `json:"version,omitempty"`
	Why     string `json:"why,omitempty"`
}

func (w *Work) native() shipNative {
	if w.Native == nil {
		w.Native = &herdrNative{m: w.Agents}
	}
	return w.Native
}

func (w *Work) hub() shipHub {
	if w.Hub == nil {
		w.Hub = ghHub{}
	}
	return w.Hub
}

// ProbeNative says whether a Claude part ships with Claude's /ship.
func (w *Work) ProbeNative() NativeProbe {
	settings := w.ShipSettings()
	native := w.native()
	probe := NativeProbe{}
	switch {
	case settings.Native == "off":
		probe.Why = "native ship is off"
		return probe
	case os.Getenv("CLAUDE_CODE_DISABLE_SHIP") != "":
		probe.Why = "CLAUDE_CODE_DISABLE_SHIP is set"
		return probe
	case settings.NativePermissionMode == "bypassPermissions":
		probe.Why = "/ship does not run in bypassPermissions"
		return probe
	case !native.Up():
		probe.Why = "herdr is not running, and /ship only starts from a line typed into an interactive Claude"
		return probe
	}
	probe.Version = native.Version()
	switch {
	case probe.Version == "":
		probe.Why = "could not read Claude Code's version"
	case !VersionAtLeast(probe.Version, NativeShipMin):
		probe.Why = "Claude Code " + probe.Version + " is older than " + NativeShipMin
	case slices.Contains(settings.NativeBroken, probe.Version):
		probe.Why = "/ship refused to start on Claude Code " + probe.Version + " here before"
	case slices.Contains(settings.NativeVersions, probe.Version):
		probe.Use = true
	case settings.Native == "auto":
		probe.Use, probe.Trial = true, true
	default:
		probe.Why = "Claude Code " + probe.Version + " is not on the allowlist"
	}
	return probe
}

func (w *Work) rememberNative(version string, works bool) {
	settings := w.ShipSettings()
	list := &settings.NativeBroken
	if works {
		list = &settings.NativeVersions
	}
	if version == "" || slices.Contains(*list, version) {
		return
	}
	*list = append(*list, version)
	_ = w.Store.SetSetting("ship", settings)
}

// --- shipping --------------------------------------------------------------------------

// prBody is a part's pull request description: the line closing the goal's
// GitHub issue, and its before and after pictures.
func (w *Work) prBody(goal *Goal, repo, agent string) string {
	a, err := w.Agents.Get(agent)
	if err != nil || a.Worktree == nil {
		return ""
	}
	var sections []string
	if closes := closesLine(a.Worktree.Repo, goal.Source); closes != "" {
		sections = append(sections, closes)
	}
	dir := w.Agents.shotDir(agent)
	table, err := PublishShots(a.Worktree, gitHubRepo(a.Worktree.Repo), goal.ID, repo, dir, ListScreenshots(dir, agent))
	if err != nil {
		w.logf("ship: no pictures in the pull request for %s: %v", repo, err)
	} else if table != "" {
		sections = append(sections, table)
	}
	return strings.Join(sections, "\n\n")
}

// StartShip opens a pull request for every unmerged branch of a finished goal
// and starts watching them.
func (w *Work) StartShip(ctx context.Context, id int64, by string, force ...bool) (*Ship, error) {
	w.shipping.Lock()
	defer w.shipping.Unlock()
	goal, err := w.Store.Goal(id)
	if err != nil || goal == nil {
		return nil, cmp.Or(err, httpErr(404, "no goal %d", id))
	}
	if old, _ := w.Store.Ship(id); old != nil && shipActive(old.State) {
		return nil, httpErr(409, "goal %d is already shipping", id)
	}
	view, err := w.goalView(id)
	if err != nil {
		return nil, err
	}
	overridden := len(force) > 0 && force[0] && view.Check != nil && (view.State == "verifying" || view.State == "needs-you") && view.Check.State != CheckRunning
	switch {
	case overridden:
	case view.State == "done":
	case view.State == "verifying":
		return nil, httpErr(409, "goal %d is being checked in a fresh agent; it ships once the check passes (force ships past a check that failed)", id)
	}
	switch view.State {
	case "done", "verifying":
	case "needs-you":
		if !overridden {
			return nil, httpErr(409, "goal %d needs you; it ships once every part is done and checked", id)
		}
	case "merged":
		return nil, httpErr(409, "goal %d is merged already", id)
	case "closed":
		return nil, httpErr(409, "goal %d is closed", id)
	case "draft":
		return nil, httpErr(409, "goal %d has not started", id)
	default:
		return nil, httpErr(409, "goal %d is %s; it ships once every part is done", id, view.State)
	}
	latest, err := w.latestPart(id)
	if err != nil {
		return nil, err
	}
	ship := &Ship{GoalID: id, State: ShipShipping, By: by, StartedAt: w.Store.ms(), Parts: []ShipPart{}}
	probe := w.ProbeNative()
	for _, repo := range goal.Repos {
		task, ok := latest[repo]
		if !ok || task.Branch == nil || task.Merged || task.Status != "done" {
			continue
		}
		p := ShipPart{Repo: repo, Agent: task.Agent, Mode: "sindri"}
		body := w.prBody(goal, repo, task.Agent)
		if url, err := w.hub().Open(w.Agents, task.Agent, func(string) PRText { return PRText{Title: goal.Title, Body: body} }); err != nil {
			p.Error = err.Error()
		} else {
			p.URL = url
		}
		if a, err := w.Agents.Get(task.Agent); err == nil && (a.Engine == "" || a.Engine == "claude") && probe.Use {
			p.Mode, p.NativeVersion = "native", probe.Version
		}
		ship.Parts = append(ship.Parts, p)
	}
	if len(ship.Parts) == 0 {
		return nil, httpErr(409, "goal %d has no unmerged branch to ship", id)
	}
	var failed []string
	for _, p := range ship.Parts {
		if p.Error != "" {
			failed = append(failed, p.Repo+": "+p.Error)
		}
	}
	if len(failed) > 0 {
		ship.State, ship.Note = ShipNeedsYou, "could not open every pull request; "+strings.Join(failed, "; ")
	}
	if err := w.Store.SaveShip(ship); err != nil {
		return nil, err
	}
	if ship.State == ShipNeedsYou {
		w.tellShip(ctx, goal, ship)
	}
	if !w.noShipKick {
		go func() { _ = w.ShipTick(context.WithoutCancel(ctx)) }()
	}
	return ship, nil
}

// StopShip stops watching a goal's pull requests; they stay open.
func (w *Work) StopShip(id int64) (*Ship, error) {
	w.shipping.Lock()
	defer w.shipping.Unlock()
	ship, err := w.Store.Ship(id)
	if err != nil || ship == nil {
		return nil, cmp.Or(err, httpErr(404, "goal %d is not shipping", id))
	}
	if !shipActive(ship.State) && ship.State != ShipNeedsYou {
		return nil, httpErr(409, "goal %d is %s", id, ship.State)
	}
	ship.State, ship.Note = ShipStopped, "stopped; the pull requests stay open"
	return ship, w.Store.SaveShip(ship)
}

// ShipTick is one pass over every goal shipping, and starts the night's
// finished goals shipping.
func (w *Work) ShipTick(ctx context.Context) error {
	w.shipNight(ctx)
	w.shipping.Lock()
	defer w.shipping.Unlock()
	ships, err := w.Store.Ships()
	if err != nil {
		return err
	}
	for i := range ships {
		if shipActive(ships[i].State) {
			w.advance(ctx, &ships[i])
		}
	}
	return nil
}

// shipNight ships the goals the night shift started once their parts are done.
func (w *Work) shipNight(ctx context.Context) {
	if !w.ShipSettings().Night {
		return
	}
	var run NightRun
	if !w.Store.Setting("night-run", &run) || len(run.Goals) == 0 {
		return
	}
	for _, id := range run.Goals {
		if old, _ := w.Store.Ship(id); old != nil {
			continue
		}
		if view, err := w.goalView(id); err == nil && view.State == "done" {
			if _, err := w.StartShip(ctx, id, "night"); err != nil {
				w.logf("ship: could not ship night goal %d: %v", id, err)
			}
		}
	}
}

// advance looks at each pull request once and moves the ship on.
func (w *Work) advance(ctx context.Context, ship *Ship) {
	goal, _ := w.Store.Goal(ship.GoalID)
	if goal == nil {
		ship.State, ship.Note = ShipStopped, "the goal is gone"
		_ = w.Store.SaveShip(ship)
		return
	}
	before := ship.State
	settings := w.ShipSettings()
	var trouble []string
	for i := range ship.Parts {
		if why := w.advancePart(ship, &ship.Parts[i], settings); why != "" {
			trouble = append(trouble, ship.Parts[i].Repo+": "+why)
		}
	}
	switch {
	case len(trouble) > 0:
		ship.State, ship.Note = ShipNeedsYou, strings.Join(trouble, "; ")
	case !slices.ContainsFunc(ship.Parts, func(p ShipPart) bool { return !p.Merged }):
		ship.State, ship.Note = ShipShipped, "every pull request merged"
	case !slices.ContainsFunc(ship.Parts, func(p ShipPart) bool { return !p.Merged && !w.partReady(p) }):
		w.mergeAll(ship)
	case !slices.ContainsFunc(ship.Parts, func(p ShipPart) bool {
		return !p.Merged && (p.CI != "passing" || p.Conflicts || p.Fixing || p.Review == "changes-requested")
	}):
		ship.State, ship.Note = ShipApproval, "green; waiting for an approval"
	default:
		ship.State, ship.Note = ShipShipping, shipProgress(ship)
	}
	_ = w.Store.SaveShip(ship)
	if ship.State != before {
		w.tellShip(ctx, goal, ship)
	}
}

func shipProgress(ship *Ship) string {
	var parts []string
	for _, p := range ship.Parts {
		switch {
		case p.Merged:
			parts = append(parts, p.Repo+" merged")
		case p.Fixing:
			parts = append(parts, fmt.Sprintf("%s fixing (round %d)", p.Repo, p.Rounds))
		case p.Conflicts:
			parts = append(parts, p.Repo+" has conflicts")
		case p.CI != "":
			parts = append(parts, p.Repo+" CI "+p.CI)
		}
	}
	return strings.Join(parts, ", ")
}

// partReady is whether a pull request may merge: green, approved, without
// conflicts, and its head the same as on the last pass, so checks a fresh
// push has not reported yet are not taken for none.
func (w *Work) partReady(p ShipPart) bool {
	return p.URL != "" && p.CI == "passing" && p.Review == "approved" && !p.Conflicts && !p.Fixing && p.HeadSHA != "" && p.ReadySHA == p.HeadSHA
}

// advancePart reads one pull request and acts on it; a reason when it needs you.
func (w *Work) advancePart(ship *Ship, p *ShipPart, settings ShipSettings) string {
	if p.Merged {
		return ""
	}
	if p.URL == "" {
		return cmp.Or(p.Error, "no pull request")
	}
	a, err := w.Agents.Get(p.Agent)
	if err != nil {
		return "its agent is gone"
	}
	if p.Mode == "native" {
		w.driveNative(p, a)
	}
	p.Fixing = p.Mode == "sindri" && busy(a.Status)
	if p.Fixing {
		return ""
	}
	if p.Mode == "sindri" && a.Worktree != nil {
		if err := pushAhead(a.Worktree); err != nil {
			return err.Error()
		}
	}
	status, err := w.hub().View(p.URL)
	if err != nil {
		p.Error = err.Error()
		return "" // GitHub may be away for a moment; try again next pass
	}
	p.Error = ""
	switch status.State {
	case "MERGED":
		p.Merged = true
		w.landed(a)
		return ""
	case "CLOSED":
		return "the pull request was closed"
	}
	p.CI, p.Review, p.Conflicts = status.CI(), status.Review(), status.Mergeable == "CONFLICTING"
	if p.Review == "waiting" && p.ApprovedSHA != "" && p.ApprovedSHA == status.HeadSHA {
		p.Review = "approved"
	}
	moved := status.HeadSHA != p.HeadSHA
	p.ReadySHA = ""
	if !moved && p.CI == "passing" && p.Review == "approved" && !p.Conflicts {
		p.ReadySHA = status.HeadSHA
	}
	p.HeadSHA = status.HeadSHA
	needsFix := p.CI == "failing" || p.Review == "changes-requested" || p.Conflicts
	if !needsFix {
		return ""
	}
	if p.Mode == "native" {
		// Claude's watch fixes it; Sindri counts each new head that still fails.
		if moved || p.FixedSHA == "" {
			if p.FixedSHA != "" {
				p.Rounds++
			}
			p.FixedSHA, p.AskedAt = p.HeadSHA, w.Store.ms()
		}
		if p.Rounds > settings.MaxRounds {
			return fmt.Sprintf("still failing after %d fixes by Claude's /ship", settings.MaxRounds)
		}
		// A watch that pushed nothing for half an hour has stopped: Sindri takes over.
		if w.Store.ms()-p.AskedAt > nativeStall.Milliseconds() {
			w.logf("ship: Claude's /ship pushed nothing to %s for %s; Sindri takes over", p.URL, nativeStall)
			p.Mode, p.NativeState, p.FixedSHA = "sindri", "stalled", ""
		}
		return ""
	}
	// Already asked for this head: wait a while for the fix to show before asking again.
	if p.FixedSHA == p.HeadSHA && w.Store.ms()-p.AskedAt < (2*time.Minute).Milliseconds() {
		return ""
	}
	if p.Rounds >= settings.MaxRounds {
		return fmt.Sprintf("still failing after %d rounds of fixes", settings.MaxRounds)
	}
	if _, err := w.Tell(p.Agent, w.FixPrompt(p.URL, a, status)); err != nil {
		return "could not ask its agent to fix it: " + err.Error()
	}
	p.Rounds++
	p.FixedSHA, p.AskedAt, p.Fixing = p.HeadSHA, w.Store.ms(), true
	return ""
}

// FixPrompt tells an agent what is wrong with its pull request.
func (w *Work) FixPrompt(url string, a *Agent, status PRStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Your pull request %s is not ready to merge yet. Fix what follows, in this worktree, and commit. Sindri pushes your commits; do not force-push or rewrite history.\n", url)
	for _, c := range status.Checks {
		if c.State != "failing" {
			continue
		}
		fmt.Fprintf(&b, "\nFailing check: %s %s\n", c.Name, c.URL)
		if log := w.hub().FailedLog(c); log != "" {
			fmt.Fprintf(&b, "End of its log:\n```\n%s\n```\n", log)
		}
	}
	if status.Mergeable == "CONFLICTING" && a.Worktree != nil {
		fmt.Fprintf(&b, "\nIt conflicts with %s. Fetch origin, merge origin/%s into your branch (merge, not rebase), resolve the conflicts and commit the merge.\n", a.Worktree.Base, a.Worktree.Base)
	}
	if status.Review() == "changes-requested" {
		b.WriteString("\nA reviewer asked for changes:\n")
		for _, r := range status.Reviews {
			if r.State == "CHANGES_REQUESTED" && strings.TrimSpace(r.Body) != "" {
				fmt.Fprintf(&b, "- %s: %s\n", r.Author, clip(strings.TrimSpace(r.Body), 2000))
			}
		}
		b.WriteString("Read the inline comments too: gh pr view " + url + " --comments, and gh api for the review comments.\n")
	}
	return b.String()
}

// driveNative opens the /ship pane, types /ship into it and checks that it
// started; a refusal falls back to Sindri's own flow and remembers the version.
func (w *Work) driveNative(p *ShipPart, a *Agent) {
	native := w.native()
	now := w.Store.ms()
	fallback := func(why string, broken bool) {
		if broken {
			w.rememberNative(p.NativeVersion, false)
		}
		w.logf("ship: %s falls back to Sindri's own ship: %s", p.Repo, why)
		p.Mode, p.NativeState = "sindri", "refused"
	}
	switch p.NativeState {
	case "":
		if a.Worktree == nil || !native.Up() {
			fallback("no worktree or herdr", false)
			return
		}
		pane, err := native.Open(a.Worktree.Path, PrefixedHerdrName("ship-", a.Worktree.Path), w.ShipSettings().NativePermissionMode)
		if err != nil {
			fallback("could not open a pane: "+err.Error(), false)
			return
		}
		p.NativePane, p.NativeState, p.NativeAt = pane, "opened", now
	case "opened":
		if err := native.Send(p.NativePane, "/ship "+p.URL); err != nil {
			if now-p.NativeAt > (5 * time.Minute).Milliseconds() {
				fallback("Claude never got ready for /ship: "+err.Error(), false)
			}
			return
		}
		p.NativeState, p.NativeAt = "sent", now
	case "sent":
		if now-p.NativeAt < (20 * time.Second).Milliseconds() {
			return
		}
		screen, err := native.Screen(p.NativePane)
		if err != nil {
			return
		}
		if nothingStarted.MatchString(screen) {
			fallback("/ship said nothing started", true)
			return
		}
		p.NativeState = "watching"
		w.rememberNative(p.NativeVersion, true)
	}
}

var nothingStarted = regexp.MustCompile(`(?i)nothing started`)

// nativeStall is how long a failing pull request may sit with no push from Claude's /ship.
const nativeStall = 30 * time.Minute

// ApproveShip approves every unmerged pull request at its current head, for
// the merge gate: GitHub does not let you approve your own.
func (w *Work) ApproveShip(id int64) (*Ship, error) {
	w.shipping.Lock()
	defer w.shipping.Unlock()
	ship, err := w.Store.Ship(id)
	if err != nil || ship == nil {
		return nil, cmp.Or(err, httpErr(404, "goal %d is not shipping", id))
	}
	if !shipActive(ship.State) {
		return nil, httpErr(409, "goal %d is %s", id, ship.State)
	}
	for i := range ship.Parts {
		p := &ship.Parts[i]
		if p.Merged {
			continue
		}
		if p.HeadSHA == "" {
			return nil, httpErr(409, "the pull request for %s has not been read yet; try again in a minute", p.Repo)
		}
		p.ApprovedSHA = p.HeadSHA
	}
	ship.Note = "approved by you"
	return ship, w.Store.SaveShip(ship)
}

// mergeAll merges every ready pull request, once all are ready.
func (w *Work) mergeAll(ship *Ship) {
	var merged, failed []string
	for i := range ship.Parts {
		p := &ship.Parts[i]
		if p.Merged {
			continue
		}
		if err := w.hub().Merge(p.URL); err != nil {
			failed = append(failed, p.Repo+": "+firstLine(err))
			continue
		}
		p.Merged = true
		merged = append(merged, p.Repo)
		if a, err := w.Agents.Get(p.Agent); err == nil {
			w.landed(a)
		}
	}
	if len(failed) > 0 {
		note := "the merge failed for " + strings.Join(failed, "; ")
		if len(merged) > 0 {
			note += "; merged already: " + strings.Join(merged, ", ")
		}
		ship.State, ship.Note = ShipNeedsYou, note
		return
	}
	ship.State, ship.Note = ShipShipped, "merged "+strings.Join(merged, ", ")
}

// landed brings the merge into your checkout's base branch when it can do so
// without touching your work, so the goal reads as merged, and marks the agent.
func (w *Work) landed(a *Agent) {
	if a.Worktree == nil {
		return
	}
	syncBase(a.Worktree)
	w.Agents.markMerged(a.ID)
}

// pushAhead pushes commits the agent made on its branch since the last push.
func pushAhead(wt *Worktree) error {
	if !exists(wt.Path) || !wt.branchExists() {
		return nil
	}
	upstream := "origin/" + wt.Branch
	if !gitOK(wt.Repo, "rev-parse", "--verify", "--quiet", upstream) {
		return nil
	}
	if count(wt.Repo, "rev-list", "--count", upstream+".."+wt.Branch) == 0 {
		return nil
	}
	if _, err := git(wt.Path, "push", "origin", wt.Branch); err != nil {
		return fmt.Errorf("could not push the fix: %s", firstLine(err))
	}
	return nil
}

// syncBase fast-forwards the local base branch to the remote one, only when
// that changes nothing of yours.
func syncBase(wt *Worktree) {
	if _, ok := tryGit(wt.Repo, "fetch", "origin", wt.Base); !ok {
		return
	}
	current, _ := tryGit(wt.Repo, "branch", "--show-current")
	if current != wt.Base {
		_, _ = tryGit(wt.Repo, "fetch", "origin", wt.Base+":"+wt.Base)
		return
	}
	if status, _ := tryGit(wt.Repo, "status", "--porcelain", "--untracked-files=no"); status == "" {
		_, _ = tryGit(wt.Repo, "merge", "--ff-only", "FETCH_HEAD")
	}
}

// markMerged records that an agent's branch merged elsewhere (on GitHub).
func (m *Manager) markMerged(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a := m.agents[id]; a != nil && a.MergedAt == 0 {
		a.MergedAt = m.ms()
		m.touchLocked(a)
	}
}

// tellShip tells you a ship moved: awaiting approval, needs you, shipped.
func (w *Work) tellShip(ctx context.Context, goal *Goal, ship *Ship) {
	if w.Hermodr == nil || !w.Hermodr.On() {
		return
	}
	var title, priority string
	switch ship.State {
	case ShipApproval:
		title, priority = "Ready to merge once approved: "+goal.Title, "normal"
	case ShipNeedsYou:
		title, priority = "Shipping needs you: "+goal.Title, "high"
	case ShipShipped:
		title, priority = "Shipped: "+goal.Title, "normal"
	default:
		return
	}
	var urls []string
	for _, p := range ship.Parts {
		if p.URL != "" {
			urls = append(urls, p.URL)
		}
	}
	text := strings.TrimSpace(ship.Note + "\n" + strings.Join(urls, "\n"))
	if err := w.Hermodr.Tell(ctx, tell.Message{Title: title, Text: text, Priority: priority, Link: first(urls)}); err != nil {
		w.logf("ship: could not tell you about goal %d: %v", goal.ID, err)
	}
}

func first(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

// shipNext is a goal's next step while it ships.
func shipNext(ship *Ship) (GoalNext, bool) {
	switch ship.State {
	case ShipShipping:
		return GoalNext{Action: "none", Text: "Shipping: " + cmp.Or(ship.Note, "opening pull requests")}, true
	case ShipApproval:
		return GoalNext{Action: "approve", Text: "Approve the pull requests to merge them (on GitHub, or here)"}, true
	case ShipNeedsYou:
		return GoalNext{Action: "answer", Text: "Shipping needs you: " + ship.Note}, true
	}
	return GoalNext{}, false
}

// --- routes ----------------------------------------------------------------------------

func (w *Work) mountShip(p *part.Part) {
	goalID := func(rw http.ResponseWriter, r *http.Request) (int64, bool) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			part.Error(rw, http.StatusBadRequest, "the goal id must be a number")
			return 0, false
		}
		return id, true
	}
	p.Handle("GET /v1/goals/{id}/ship", func(rw http.ResponseWriter, r *http.Request) {
		id, ok := goalID(rw, r)
		if !ok {
			return
		}
		ship, err := w.Store.Ship(id)
		if err == nil && ship == nil {
			err = httpErr(404, "goal %d never shipped", id)
		}
		answer(rw)(ship, err)
	})
	p.Handle("POST /v1/goals/{id}/ship", func(rw http.ResponseWriter, r *http.Request) {
		id, ok := goalID(rw, r)
		if !ok || !ownerOnly(rw, r, "ship a goal") {
			return
		}
		var body struct {
			Force bool `json:"force"`
		}
		_ = part.Decode(r, &body) // an empty body is no force
		ship, err := w.StartShip(r.Context(), id, "you", body.Force)
		if err != nil {
			fail(rw, err)
			return
		}
		part.JSON(rw, http.StatusAccepted, ship)
	})
	p.Handle("POST /v1/goals/{id}/ship/approve", func(rw http.ResponseWriter, r *http.Request) {
		id, ok := goalID(rw, r)
		if !ok || !ownerOnly(rw, r, "approve a goal's pull requests") {
			return
		}
		answer(rw)(w.ApproveShip(id))
	})
	p.Handle("DELETE /v1/goals/{id}/ship", func(rw http.ResponseWriter, r *http.Request) {
		id, ok := goalID(rw, r)
		if !ok || !ownerOnly(rw, r, "stop shipping a goal") {
			return
		}
		answer(rw)(w.StopShip(id))
	})
	p.Handle("GET /v1/settings/ship", func(rw http.ResponseWriter, _ *http.Request) {
		part.JSON(rw, http.StatusOK, map[string]any{"settings": w.ShipSettings(), "native": w.ProbeNative()})
	})
	p.Handle("PATCH /v1/settings/ship", func(rw http.ResponseWriter, r *http.Request) {
		if !ownerOnly(rw, r, "change how goals ship") {
			return
		}
		var body struct {
			MaxRounds            *int      `json:"maxRounds"`
			Night                *bool     `json:"night"`
			Native               *string   `json:"native"`
			NativeVersions       *[]string `json:"nativeVersions"`
			NativeBroken         *[]string `json:"nativeBroken"`
			NativePermissionMode *string   `json:"nativePermissionMode"`
		}
		if err := part.Decode(r, &body); err != nil {
			part.Error(rw, http.StatusBadRequest, err.Error())
			return
		}
		s := w.ShipSettings()
		var bad error
		if body.MaxRounds != nil {
			if *body.MaxRounds < 0 || *body.MaxRounds > 10 {
				bad = errors.New("`maxRounds` must be 0 to 10")
			}
			s.MaxRounds = *body.MaxRounds
		}
		if body.Night != nil {
			s.Night = *body.Night
		}
		if body.Native != nil {
			if !slices.Contains(shipNativeModes, *body.Native) {
				bad = errors.New("`native` must be one of " + strings.Join(shipNativeModes, ", "))
			}
			s.Native = *body.Native
		}
		if body.NativeVersions != nil {
			s.NativeVersions = *body.NativeVersions
		}
		if body.NativeBroken != nil {
			s.NativeBroken = *body.NativeBroken
		}
		if body.NativePermissionMode != nil {
			if *body.NativePermissionMode == "bypassPermissions" || !slices.Contains(PermissionModes, *body.NativePermissionMode) {
				bad = errors.New("`nativePermissionMode` must be a permission mode other than bypassPermissions, where /ship refuses")
			}
			s.NativePermissionMode = *body.NativePermissionMode
		}
		if bad != nil {
			part.Error(rw, http.StatusBadRequest, bad.Error())
			return
		}
		if err := w.Store.SetSetting("ship", s); err != nil {
			fail(rw, err)
			return
		}
		part.JSON(rw, http.StatusOK, map[string]any{"settings": w.ShipSettings(), "native": w.ProbeNative()})
	})
}
