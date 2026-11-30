package sindri

// Checking a goal in a fresh agent. When every part of a goal is done, the
// goal is "verifying" until a new Claude agent, with no memory of the work,
// has checked it: in a clean, detached worktree of each part's branch it
// reads the goal and its pictures, the diffs, and the before and after
// screenshots, runs the tests, and gives a verdict per requirement.
//
// It fixes what is small and clear itself (a missed string, a broken import,
// a lint error) and commits it; those commits are fast-forwarded onto the
// part's branch. What is bigger goes back to the part's own agent, and once
// the parts are done again a new fresh check runs. After MaxRounds failed
// checks the goal needs you. A goal is "done", and ships, only once a check
// passed on its branches as they are now; POST .../ship with force ships past it.
//
// A part merged past the check (merged anyway, or with commits the check never
// saw, on GitHub as well as here) is noted. Once every part merged, one more
// fresh check runs on the merged code of each repo; it changes nothing, and a
// failure makes the goal need you.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"yggdrasil/internal/part"
)

const checkSchema = `
CREATE TABLE IF NOT EXISTS goal_checks (
	goal_id INTEGER PRIMARY KEY,
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS check_agents (agent TEXT PRIMARY KEY, goal_id INTEGER NOT NULL);
INSERT OR IGNORE INTO check_agents (agent, goal_id) SELECT json_extract(data, '$.agent'), goal_id FROM goal_checks WHERE json_extract(data, '$.agent') IS NOT NULL AND json_extract(data, '$.agent') != '';
`

// Check states.
const (
	CheckRunning  = "checking"
	CheckPassed   = "passed"
	CheckFailed   = "failed"    // sent back to the parts; a new check runs once they are done
	CheckNeedsYou = "needs-you" // out of rounds, or no verdict to act on
)

// GoalCheck is the fresh check of a goal.
type GoalCheck struct {
	GoalID int64  `json:"goalId"`
	State  string `json:"state"`
	// Round is how many checks have failed so far.
	Round int `json:"round"`
	// Signature is the parts' heads the verdict is about: a new commit makes it stale.
	Signature string   `json:"signature"`
	Agent     string   `json:"agent,omitempty"`
	StartedAt int64    `json:"startedAt"`
	EndedAt   int64    `json:"endedAt,omitempty"`
	Verdict   *Verdict `json:"verdict,omitempty"`
	Note      string   `json:"note,omitempty"`
	// Dir holds the check's worktrees while it runs.
	Dir string `json:"dir,omitempty"`
	// Merged is each part as it merged.
	Merged []MergedPart `json:"merged,omitempty"`
	// AfterMerge is a check of the merged code, run because a part merged past the check.
	AfterMerge bool `json:"afterMerge,omitempty"`
}

// MergedPart is one part as it merged.
type MergedPart struct {
	Repo  string `json:"repo"`
	Agent string `json:"agent"`
	// Head is the commit that merged; empty when its branch was gone before Sindri saw it.
	Head string `json:"head,omitempty"`
	// Checked is whether a passed check saw that commit.
	Checked bool `json:"checked"`
}

// Verdict is what the checking agent found.
type Verdict struct {
	Pass         bool          `json:"pass"`
	Requirements []Requirement `json:"requirements"`
	// Fixed are the small fixes it committed itself.
	Fixed []string `json:"fixed,omitempty"`
	// SendBack is what goes back to each part's agent.
	SendBack []SendBack `json:"sendBack,omitempty"`
	// Visual are mismatches it saw in the pictures.
	Visual []string `json:"visual,omitempty"`
}

// Requirement is one thing the goal asks for.
type Requirement struct {
	Text string `json:"text"`
	Met  bool   `json:"met"`
	Repo string `json:"repo,omitempty"`
	Why  string `json:"why,omitempty"`
}

// SendBack is the missing work for one part.
type SendBack struct {
	Repo    string   `json:"repo"`
	Missing []string `json:"missing"`
}

// VerifySettings are how goals are checked.
type VerifySettings struct {
	On        bool `json:"on"`
	MaxRounds int  `json:"maxRounds"`
}

// VerifySettings are the settings, with their defaults.
func (w *Work) VerifySettings() VerifySettings {
	s := VerifySettings{On: true, MaxRounds: 3}
	w.Store.Setting("verify", &s)
	return s
}

// --- the store -------------------------------------------------------------------------

// GoalCheck is a goal's check; nil when it was never checked.
func (s *Store) GoalCheck(goal int64) (*GoalCheck, error) {
	var data string
	if err := s.db.QueryRow(`SELECT data FROM goal_checks WHERE goal_id = ?`, goal).Scan(&data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	var check GoalCheck
	return &check, json.Unmarshal([]byte(data), &check)
}

// SaveGoalCheck keeps a goal's check.
func (s *Store) SaveGoalCheck(check *GoalCheck) error {
	data, _ := json.Marshal(check)
	_, err := s.db.Exec(`INSERT INTO goal_checks (goal_id, data) VALUES (?, ?) ON CONFLICT (goal_id) DO UPDATE SET data = excluded.data`, check.GoalID, string(data))
	return err
}

// --- the gate --------------------------------------------------------------------------

// checkPart is one part of a goal as a check sees it.
type checkPart struct {
	repo  string
	agent *Agent
}

// checkParts are the goal's current parts with an unmerged branch to check.
func (w *Work) checkParts(id int64) []checkPart {
	latest, err := w.latestPart(id)
	if err != nil {
		return nil
	}
	var parts []checkPart
	for repo, task := range latest {
		if task.Branch == nil || task.Merged || task.Status != "done" {
			continue
		}
		a, err := w.Agents.Get(task.Agent)
		if err != nil || a.Worktree == nil || !exists(a.Worktree.Path) {
			continue
		}
		parts = append(parts, checkPart{repo: repo, agent: a})
	}
	slices.SortFunc(parts, func(a, b checkPart) int { return strings.Compare(a.repo, b.repo) })
	return parts
}

// signature is the parts' repos and heads.
func signature(parts []checkPart) string {
	var heads []string
	for _, p := range parts {
		heads = append(heads, p.repo+"@"+p.agent.Worktree.Head())
	}
	return strings.Join(heads, ",")
}

// covers is whether a check saw every part as it is now. Merging a part
// drops it from the parts, so the rest still count as checked.
func covers(check *GoalCheck, sig string) bool {
	seen := strings.Split(check.Signature, ",")
	for _, head := range strings.Split(sig, ",") {
		if !slices.Contains(seen, head) {
			return false
		}
	}
	return true
}

// gateView turns a done goal into verifying, or needs-you, until a check
// passed on its branches as they are now.
func (w *Work) gateView(view *GoalView) {
	if view.ClosedAt != nil || !w.VerifySettings().On {
		return
	}
	if view.State == "merged" {
		w.gateMerged(view)
		return
	}
	if view.State != "done" {
		return
	}
	parts := w.checkParts(view.ID)
	if len(parts) == 0 {
		return // nothing to check: no branch, or every one merged
	}
	check, _ := w.Store.GoalCheck(view.ID)
	view.Check = check
	sig := signature(parts)
	switch {
	case check != nil && check.State == CheckPassed && covers(check, sig):
		return
	case check != nil && check.State == CheckNeedsYou && covers(check, sig):
		view.State = "needs-you"
		view.Next = GoalNext{Action: "answer", Text: "The goal check needs you: " + check.Note}
	default:
		view.State = "verifying"
		view.Next = GoalNext{Action: "none", Text: "Checking the goal in a fresh agent"}
	}
}

// gateMerged shows the check of a merged goal's code, once a part merged past the check.
func (w *Work) gateMerged(view *GoalView) {
	check, _ := w.Store.GoalCheck(view.ID)
	if check == nil || (!check.AfterMerge && !mergedPast(check)) || w.mergedBefore(view.ID) {
		return
	}
	view.Check = check
	switch {
	case !check.AfterMerge || check.State == CheckRunning:
		view.Next = GoalNext{Action: "none", Text: "Checking the merged code in a fresh agent"}
	case check.State == CheckNeedsYou:
		view.Next = GoalNext{Action: "answer", Text: "The check of the merged code needs you: " + check.Note}
	}
}

// mergedPast is whether a part merged without a passed check on its commit.
func mergedPast(check *GoalCheck) bool {
	return slices.ContainsFunc(check.Merged, func(m MergedPart) bool { return !m.Checked })
}

// mergedBefore is whether the goal had merged before Sindri noted merges: it is never checked after merging.
func (w *Work) mergedBefore(id int64) bool {
	var ids []int64
	w.Store.Setting("verifyMergedBefore", &ids)
	return slices.Contains(ids, id)
}

// MergeGate is whether an agent's branch may merge: a goal's branch merges
// only once a fresh check passed on it as it is now, whatever state the goal
// reads (a screenshot agent still at work keeps it "running"). Force merges
// past a check that finished without passing, as ship does, but never past a
// check that is still running. Branches outside a goal are not gated.
func (w *Work) MergeGate(agentID string, force bool) error {
	if !w.VerifySettings().On {
		return nil
	}
	tasks, err := w.Store.GoalTasks()
	if err != nil {
		return err
	}
	var task *Task
	for i := range tasks {
		if tasks[i].Agent == agentID {
			task = &tasks[i]
		}
	}
	if task == nil {
		return nil
	}
	goal, err := w.Store.Goal(*task.GoalID)
	if err != nil || goal == nil || goal.ClosedAt != nil {
		return err
	}
	a, err := w.Agents.Get(agentID)
	if err != nil || a.Worktree == nil {
		return nil // Merge itself says why it cannot
	}
	check, _ := w.Store.GoalCheck(goal.ID)
	head := nullString(task.Project, "") + "@" + a.Worktree.Head()
	switch {
	case check != nil && check.State == CheckPassed && slices.Contains(strings.Split(check.Signature, ","), head):
		return nil
	case check != nil && check.State == CheckRunning:
		return httpErr(409, "goal %d is being checked in a fresh agent; merge once the check passes", goal.ID)
	case force:
		return nil
	case check == nil || check.State == "":
		return httpErr(409, "goal %d has not been checked yet; it merges once a fresh check passes on this branch (merge anyway to skip it)", goal.ID)
	default:
		return httpErr(409, "goal %d's last check (%s) was not on this commit or did not pass; it merges once a fresh check passes (merge anyway to skip it)", goal.ID, check.State)
	}
}

// --- checking --------------------------------------------------------------------------

// VerifyTick starts checks for goals whose parts are all done, and reads the
// verdicts of the checks that finished.
func (w *Work) VerifyTick(ctx context.Context) error {
	if !w.VerifySettings().On {
		return nil
	}
	w.verifying.Lock()
	defer w.verifying.Unlock()
	views, err := w.GoalViews()
	if err != nil {
		return err
	}
	var before []int64
	if !w.Store.Setting("verifyMergedBefore", &before) {
		before = []int64{}
		for _, view := range views {
			if view.State == "merged" || view.State == "closed" {
				before = append(before, view.ID)
			}
		}
		_ = w.Store.SetSetting("verifyMergedBefore", before)
	}
	for _, view := range views {
		if view.State == "closed" || slices.Contains(before, view.ID) {
			continue
		}
		check := w.noteMerges(view.ID)
		switch {
		case check != nil && check.State == CheckRunning && check.AfterMerge:
			w.readMergedCheck(&view.Goal, check)
		case check != nil && check.State == CheckRunning:
			w.readCheck(ctx, &view.Goal, check)
		case view.State == "verifying":
			w.startCheck(&view.Goal, check)
		case view.State == "merged" && check != nil && !check.AfterMerge && mergedPast(check):
			w.startMergedCheck(&view.Goal, check)
		}
	}
	return nil
}

// noteMerges notes the goal's parts that merged since the last tick, and
// whether a passed check saw what merged; the goal's check, nil when none.
func (w *Work) noteMerges(id int64) *GoalCheck {
	check, _ := w.Store.GoalCheck(id)
	latest, err := w.latestPart(id)
	if err != nil {
		return check
	}
	noted := false
	for repo, task := range latest {
		if task.Branch == nil || !task.Merged {
			continue
		}
		if check != nil && slices.ContainsFunc(check.Merged, func(m MergedPart) bool { return m.Agent == task.Agent }) {
			continue
		}
		a, err := w.Agents.Get(task.Agent)
		if err != nil || a.Worktree == nil {
			continue
		}
		head := ""
		if a.Worktree.branchExists() {
			head, _ = tryGit(a.Worktree.Repo, "rev-parse", "--short", a.Worktree.Branch)
		}
		passed := check != nil && check.State == CheckPassed
		checked := passed && (head == "" || slices.Contains(strings.Split(check.Signature, ","), repo+"@"+head))
		if check == nil {
			check = &GoalCheck{GoalID: id}
		}
		check.Merged = append(check.Merged, MergedPart{Repo: repo, Agent: task.Agent, Head: head, Checked: checked})
		noted = true
		if !checked {
			w.logf("verify: goal %d's %s part merged past the check", id, repo)
		}
	}
	if noted {
		_ = w.Store.SaveGoalCheck(check)
	}
	return check
}

// mergedParts are the goal's merged parts, for a check of the merged code.
func (w *Work) mergedParts(id int64) []checkPart {
	latest, err := w.latestPart(id)
	if err != nil {
		return nil
	}
	var parts []checkPart
	for repo, task := range latest {
		if task.Branch == nil || !task.Merged {
			continue
		}
		if a, err := w.Agents.Get(task.Agent); err == nil && a.Worktree != nil {
			parts = append(parts, checkPart{repo: repo, agent: a})
		}
	}
	slices.SortFunc(parts, func(a, b checkPart) int { return strings.Compare(a.repo, b.repo) })
	return parts
}

// mergedRef is where a part's work merged: origin's base when it is ahead of
// your checkout, as after a pull request merged on GitHub.
func mergedRef(wt *Worktree) string {
	_, _ = tryGit(wt.Repo, "fetch", "-q", "origin", wt.Base)
	remote := "origin/" + wt.Base
	if gitOK(wt.Repo, "show-ref", "--verify", "--quiet", "refs/remotes/"+remote) && gitOK(wt.Repo, "merge-base", "--is-ancestor", wt.Base, remote) {
		return remote
	}
	return wt.Base
}

// startMergedCheck checks the merged code of each repo in a fresh agent.
func (w *Work) startMergedCheck(goal *Goal, last *GoalCheck) *GoalCheck {
	parts := w.mergedParts(goal.ID)
	if len(parts) == 0 {
		return last
	}
	check := &GoalCheck{GoalID: goal.ID, State: CheckRunning, Round: last.Round, Merged: last.Merged, AfterMerge: true, StartedAt: w.Store.ms()}
	check.Dir = filepath.Join(w.Agents.worktreesRoot(), fmt.Sprintf("check-%d-%d", goal.ID, check.StartedAt))
	if err := os.MkdirAll(check.Dir, 0o755); err != nil {
		return w.checkNeedsYou(check, "could not make the check's folder: "+err.Error())
	}
	var places []string
	for _, p := range parts {
		dir := checkPlace(check, p.repo)
		if _, err := git(p.agent.Worktree.Repo, "worktree", "add", "--detach", dir, mergedRef(p.agent.Worktree)); err != nil {
			removeCheckDir(check, parts)
			return w.checkNeedsYou(check, fmt.Sprintf("could not make a clean worktree of the merged %s: %s", p.repo, firstLine(err)))
		}
		places = append(places, dir)
	}
	start := w.startChecker
	if start == nil {
		start = w.Agents.Start
	}
	a, err := start(StartRequest{Cwd: check.Dir, Label: Clip("check merged: "+goal.Title, 60), Prompt: w.mergedPrompt(goal, parts, places),
		PermissionMode: "auto", NoRemote: true, Engine: "claude", Model: w.checkModel(goal),
		DisallowedTools: []string{"Bash(git push:*)", "Bash(git commit:*)", "Bash(git checkout:*)", "Bash(git switch:*)", "Bash(git reset:*)", "Bash(git rebase:*)", "Bash(git worktree:*)"}})
	if err != nil {
		removeCheckDir(check, parts)
		return w.checkNeedsYou(check, "could not start the checking agent: "+err.Error())
	}
	check.Agent = a.ID
	_ = w.Store.SaveGoalCheck(check)
	w.logf("verify: checking goal %d's merged code in agent %s", goal.ID, a.ID)
	return check
}

// readMergedCheck reads the verdict on a goal's merged code: nothing goes
// back to a part, so what is not met needs you.
func (w *Work) readMergedCheck(goal *Goal, check *GoalCheck) {
	a, err := w.Agents.Get(check.Agent)
	if err != nil {
		w.checkNeedsYou(check, "the checking agent is gone")
		return
	}
	if busy(a.Status) {
		return
	}
	defer removeCheckDir(check, w.mergedParts(goal.ID))
	check.EndedAt = w.Store.ms()
	verdict, err := ReadVerdict(cmp.Or(a.Result, a.LastText))
	if err != nil {
		w.checkNeedsYou(check, "the checking agent gave no verdict: "+err.Error())
		return
	}
	check.Verdict = verdict
	if !verdict.Pass {
		w.checkNeedsYou(check, "the merged code does not meet the goal: "+unmet(verdict))
		return
	}
	check.State = CheckPassed
	_ = w.Store.SaveGoalCheck(check)
	w.logf("verify: goal %d's merged code passed", goal.ID)
}

// RecheckGoal starts a fresh check now, whatever the last one said.
func (w *Work) RecheckGoal(id int64) (*GoalCheck, error) {
	w.verifying.Lock()
	defer w.verifying.Unlock()
	goal, err := w.Store.Goal(id)
	if err != nil || goal == nil {
		return nil, cmp.Or(err, httpErr(404, "no goal %d", id))
	}
	check, _ := w.Store.GoalCheck(id)
	if check != nil && check.State == CheckRunning {
		return nil, httpErr(409, "goal %d is being checked", id)
	}
	if len(w.checkParts(id)) == 0 {
		return nil, httpErr(409, "goal %d has no finished, unmerged branch to check", id)
	}
	return w.startCheck(goal, check), nil
}

// startCheck makes detached worktrees of the parts' branches and starts the checking agent.
func (w *Work) startCheck(goal *Goal, last *GoalCheck) *GoalCheck {
	parts := w.checkParts(goal.ID)
	if len(parts) == 0 {
		return last
	}
	for _, p := range parts {
		if w.Agents.shooting(p.agent.ID) {
			return last // the pictures come first
		}
	}
	check := &GoalCheck{GoalID: goal.ID, State: CheckRunning, Signature: signature(parts), StartedAt: w.Store.ms()}
	if last != nil {
		check.Round, check.Merged = last.Round, last.Merged
	}
	check.Dir = filepath.Join(w.Agents.worktreesRoot(), fmt.Sprintf("check-%d-%d", goal.ID, check.StartedAt))
	if err := os.MkdirAll(check.Dir, 0o755); err != nil {
		return w.checkNeedsYou(check, "could not make the check's folder: "+err.Error())
	}
	var places []string
	for _, p := range parts {
		wt := p.agent.Worktree
		dir := checkPlace(check, p.repo)
		if _, err := git(wt.Repo, "worktree", "add", "--detach", dir, wt.Branch); err != nil {
			removeCheckDir(check, parts)
			return w.checkNeedsYou(check, fmt.Sprintf("could not make a clean worktree of %s: %s", p.repo, firstLine(err)))
		}
		places = append(places, dir)
	}
	allowed := []string{}
	for _, p := range parts {
		allowed = append(allowed, "Read(/"+strings.TrimPrefix(w.Agents.shotDir(p.agent.ID), "/")+"/**)")
	}
	start := w.startChecker
	if start == nil {
		start = w.Agents.Start
	}
	a, err := start(StartRequest{Cwd: check.Dir, Label: Clip("check: "+goal.Title, 60), Prompt: w.VerifyPrompt(goal, parts, places),
		PermissionMode: "auto", NoRemote: true, AllowedTools: allowed, Engine: "claude", Model: w.checkModel(goal),
		DisallowedTools: []string{"Bash(git push:*)", "Bash(git checkout:*)", "Bash(git switch:*)", "Bash(git reset:*)", "Bash(git rebase:*)", "Bash(git worktree:*)"}})
	if err != nil {
		removeCheckDir(check, parts)
		return w.checkNeedsYou(check, "could not start the checking agent: "+err.Error())
	}
	check.Agent = a.ID
	_, _ = w.Store.db.Exec(`INSERT OR REPLACE INTO check_agents (agent, goal_id) VALUES (?, ?)`, a.ID, goal.ID)
	_ = w.Store.SaveGoalCheck(check)
	w.logf("verify: checking goal %d in agent %s", goal.ID, a.ID)
	return check
}

func (w *Work) checkNeedsYou(check *GoalCheck, note string) *GoalCheck {
	check.State, check.Note, check.EndedAt = CheckNeedsYou, note, w.Store.ms()
	_ = w.Store.SaveGoalCheck(check)
	return check
}

// checkPlace is where a check keeps a part's worktree: the same path every time it is asked.
func checkPlace(check *GoalCheck, repo string) string {
	name := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(repo), "-"), "-")
	return filepath.Join(check.Dir, cmp.Or(name, "repo"))
}

// removeCheckDir removes the check's worktrees.
func removeCheckDir(check *GoalCheck, parts []checkPart) {
	for _, p := range parts {
		_, _ = tryGit(p.agent.Worktree.Repo, "worktree", "remove", "--force", checkPlace(check, p.repo))
	}
	_ = os.RemoveAll(check.Dir)
}

// readCheck reads a finished check's verdict and acts on it.
func (w *Work) readCheck(ctx context.Context, goal *Goal, check *GoalCheck) {
	a, err := w.Agents.Get(check.Agent)
	if err != nil {
		w.checkNeedsYou(check, "the checking agent is gone")
		return
	}
	if busy(a.Status) {
		return
	}
	parts := w.checkParts(goal.ID)
	defer removeCheckDir(check, parts)
	check.EndedAt = w.Store.ms()
	// Its own fixes land on the parts' branches first.
	var notes []string
	for _, p := range parts {
		if note := landFixes(p, checkPlace(check, p.repo)); note != "" {
			notes = append(notes, note)
		}
	}
	check.Signature = signature(parts)
	verdict, err := ReadVerdict(cmp.Or(a.Result, a.LastText))
	if err != nil {
		w.checkNeedsYou(check, "the checking agent gave no verdict: "+err.Error())
		return
	}
	check.Verdict = verdict
	if len(notes) > 0 {
		check.Note = strings.Join(notes, "; ")
	}
	if verdict.Pass {
		check.State = CheckPassed
		_ = w.Store.SaveGoalCheck(check)
		w.logf("verify: goal %d passed", goal.ID)
		return
	}
	check.Round++
	settings := w.VerifySettings()
	if check.Round > settings.MaxRounds {
		w.checkNeedsYou(check, fmt.Sprintf("still not met after %d checks: %s", settings.MaxRounds, unmet(verdict)))
		return
	}
	sent := 0
	for _, back := range verdict.SendBack {
		i := slices.IndexFunc(parts, func(p checkPart) bool { return strings.EqualFold(p.repo, back.Repo) })
		if i < 0 || len(back.Missing) == 0 {
			continue
		}
		if _, err := w.Tell(parts[i].agent.ID, SendBackPrompt(goal, back.Missing, verdict.Visual)); err != nil {
			w.logf("verify: could not send goal %d back to %s: %v", goal.ID, back.Repo, err)
			continue
		}
		sent++
	}
	if sent == 0 {
		w.checkNeedsYou(check, "not met, and nothing to send back to a part: "+unmet(verdict))
		return
	}
	check.State, check.Note = CheckFailed, fmt.Sprintf("sent back to %d part%s: %s", sent, plural(sent), unmet(verdict))
	_ = w.Store.SaveGoalCheck(check)
}

func unmet(v *Verdict) string {
	var lines []string
	for _, r := range v.Requirements {
		if !r.Met {
			lines = append(lines, r.Text)
		}
	}
	lines = append(lines, v.Visual...)
	if len(lines) == 0 {
		return "no reason given"
	}
	return strings.Join(lines, "; ")
}

// landFixes fast-forwards a part's branch to the commits the checker made in
// its detached worktree; a note when they could not land.
func landFixes(p checkPart, dir string) string {
	head, ok := tryGit(dir, "rev-parse", "HEAD")
	wt := p.agent.Worktree
	tip := wt.Head()
	if !ok || head == "" || head == tip {
		return ""
	}
	if !gitOK(wt.Repo, "merge-base", "--is-ancestor", tip, head) {
		return p.repo + ": the checker's fixes do not follow the branch, so they were left out"
	}
	if _, err := git(wt.Path, "merge", "--ff-only", head); err != nil {
		return p.repo + ": could not take the checker's fixes: " + firstLine(err)
	}
	return ""
}

// ReadVerdict reads the JSON after the last VERDICT line of the checker's answer.
func ReadVerdict(text string) (*Verdict, error) {
	at := strings.LastIndex(text, "VERDICT")
	if at < 0 {
		return nil, errors.New("no VERDICT line")
	}
	rest := text[at:]
	start, end := strings.Index(rest, "{"), strings.LastIndex(rest, "}")
	if start < 0 || end < start {
		return nil, errors.New("no JSON after VERDICT")
	}
	var v Verdict
	if err := json.Unmarshal([]byte(rest[start:end+1]), &v); err != nil {
		return nil, fmt.Errorf("the verdict is not valid JSON: %w", err)
	}
	// A requirement not met is a failure, whatever pass says.
	if slices.ContainsFunc(v.Requirements, func(r Requirement) bool { return !r.Met }) || len(v.Visual) > 0 {
		v.Pass = false
	}
	return &v, nil
}

// VerifyPrompt is the checking agent's task.
func (w *Work) VerifyPrompt(goal *Goal, parts []checkPart, places []string) string {
	var b strings.Builder
	w.checkIntro(&b, goal)
	b.WriteString("\nThe parts, each a clean detached worktree of its branch:\n")
	for i, p := range parts {
		wt := p.agent.Worktree
		fmt.Fprintf(&b, "- %s: %s (branch %s, cut from %s; see `git diff %s...HEAD`)\n", p.repo, places[i], wt.Branch, wt.Base, wt.Base)
		shots := ListScreenshots(w.Agents.shotDir(p.agent.ID), p.agent.ID)
		for _, s := range shots {
			kind := "after"
			if s.Before {
				kind = "before"
			}
			fmt.Fprintf(&b, "    picture (%s, view %s): %s\n", kind, s.View, filepath.Join(w.Agents.shotDir(p.agent.ID), s.Name))
		}
	}
	b.WriteString(`
What to do:
1. Break the goal into the requirements it states. Background and ideas marked optional are not requirements.
2. For each, check the diff and the code, not commit messages. Run the project's tests and checks (package.json's test/check scripts, go test, and so on) in each worktree.
3. Read every before and after picture. Compare the after pictures with the goal and with its design pictures; a visible change that does not match what the goal asks for, or a broken layout, cut-off text or an error page, is a visual mismatch.
4. Fix what is small and clear yourself, in that worktree, and commit it (a missed string, a broken import, a failing lint, a typo): then check again. Never push, switch branches or rewrite history. Anything bigger (a missing feature, a design that differs, a failing test you cannot fix in a few lines) goes back to the part: do not build it yourself.
5. Stop every process you started.

End your final message with a line VERDICT and then one JSON object, and nothing after it:
VERDICT
{"pass": true|false,
 "requirements": [{"text": "...", "met": true|false, "repo": "...", "why": "one line"}],
 "fixed": ["what you fixed yourself, one line each"],
 "sendBack": [{"repo": "...", "missing": ["what that part must still do, one line each"]}],
 "visual": ["each visual mismatch, one line"]}
pass is true only when every requirement is met and there is no visual mismatch.`)
	return b.String()
}

// checkIntro is the goal as every check reads it.
func (w *Work) checkIntro(b *strings.Builder, goal *Goal) {
	b.WriteString("You check, with fresh eyes, whether a goal is really done. Other agents did the work; you have no memory of it and must not trust their account. Check the work itself.\n\n")
	fmt.Fprintf(b, "Goal %d: %s\n", goal.ID, goal.Title)
	if goal.Context != "" {
		b.WriteString("\nContext (background for the goal, not the goal itself):\n" + goal.Context + "\n")
	}
	if lines := w.goalPictureLines(goal); len(lines) > 0 {
		b.WriteString("\nThe goal's own pictures (design: how it should look; current: how it looked before). Read each with the Read tool:\n" + strings.Join(lines, "\n") + "\n")
	}
}

// mergedPrompt is the task of a check of a goal's merged code.
func (w *Work) mergedPrompt(goal *Goal, parts []checkPart, places []string) string {
	var b strings.Builder
	w.checkIntro(&b, goal)
	b.WriteString("\nThe goal's work is merged, and at least one part merged without a passed check. Each repo is a clean detached worktree of the branch it merged into, as it is now:\n")
	for i, p := range parts {
		wt := p.agent.Worktree
		fmt.Fprintf(&b, "- %s: %s (%s, with the goal's branch %s merged into it; find its commits with `git log`)\n", p.repo, places[i], wt.Base, wt.Branch)
	}
	b.WriteString(`
What to do:
1. Break the goal into the requirements it states. Background and ideas marked optional are not requirements.
2. For each, check the merged code, not commit messages. Run the project's tests and checks (package.json's test/check scripts, go test, and so on) in each worktree.
3. Change and commit nothing: the work is merged. Report what is wrong.
4. Stop every process you started.

End your final message with a line VERDICT and then one JSON object, and nothing after it:
VERDICT
{"pass": true|false,
 "requirements": [{"text": "...", "met": true|false, "repo": "...", "why": "one line"}]}
pass is true only when every requirement is met.`)
	return b.String()
}

// SendBackPrompt tells a part's agent what the fresh check found missing.
func SendBackPrompt(goal *Goal, missing, visual []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "A fresh check of goal %d (%s) found it is not done yet. Do the following, commit, and say what you did:\n", goal.ID, goal.Title)
	for _, m := range missing {
		b.WriteString("- " + m + "\n")
	}
	if len(visual) > 0 {
		b.WriteString("\nWhat looked wrong in the pictures:\n")
		for _, v := range visual {
			b.WriteString("- " + v + "\n")
		}
	}
	return b.String()
}

// shooting is whether a screenshot agent for that agent is still at work.
func (m *Manager) shooting(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.agents {
		if a.ScreenshotFor == id && (busy(a.Status)) {
			return true
		}
	}
	return false
}

// --- routes ----------------------------------------------------------------------------

func (w *Work) mountVerify(p *part.Part) {
	p.Handle("POST /v1/goals/{id}/check", func(rw http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			part.Error(rw, http.StatusBadRequest, "the goal id must be a number")
			return
		}
		if !ownerOnly(rw, r, "check a goal") {
			return
		}
		check, err := w.RecheckGoal(id)
		if err != nil {
			fail(rw, err)
			return
		}
		part.JSON(rw, http.StatusAccepted, check)
	})
	p.Handle("GET /v1/settings/verify", func(rw http.ResponseWriter, _ *http.Request) {
		part.JSON(rw, http.StatusOK, w.VerifySettings())
	})
	p.Handle("PATCH /v1/settings/verify", func(rw http.ResponseWriter, r *http.Request) {
		if !ownerOnly(rw, r, "change how goals are checked") {
			return
		}
		var body struct {
			On        *bool `json:"on"`
			MaxRounds *int  `json:"maxRounds"`
		}
		if err := part.Decode(r, &body); err != nil || (body.On == nil && body.MaxRounds == nil) {
			part.Error(rw, http.StatusBadRequest, "give `on` or `maxRounds`")
			return
		}
		s := w.VerifySettings()
		if body.On != nil {
			s.On = *body.On
		}
		if body.MaxRounds != nil {
			if *body.MaxRounds < 0 || *body.MaxRounds > 10 {
				part.Error(rw, http.StatusBadRequest, "`maxRounds` must be 0 to 10")
				return
			}
			s.MaxRounds = *body.MaxRounds
		}
		if err := w.Store.SetSetting("verify", s); err != nil {
			fail(rw, err)
			return
		}
		part.JSON(rw, http.StatusOK, s)
	})
}
