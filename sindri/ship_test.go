package sindri

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHub is GitHub for shipping: one pull request per agent, whose status
// the test sets.
type fakeHub struct {
	mu      sync.Mutex
	status  map[string]PRStatus // by url
	merged  []string
	failFor string // url whose merge fails
	opened  []string
	titles  []string
}

func (h *fakeHub) Open(_ *Manager, agent string, text func(string) PRText) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.titles = append(h.titles, text("").Title)
	url := "https://github.com/o/r/pull/" + fmt.Sprint(len(h.opened)+1)
	h.opened = append(h.opened, agent)
	return url, nil
}

func (h *fakeHub) View(url string) (PRStatus, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.status[url]; ok {
		return s, nil
	}
	return PRStatus{State: "OPEN", HeadSHA: "a1", Mergeable: "MERGEABLE", Checks: []PRCheck{{Name: "test", State: "pending"}}}, nil
}

func (h *fakeHub) set(url string, s PRStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.status == nil {
		h.status = map[string]PRStatus{}
	}
	h.status[url] = s
}

func (h *fakeHub) Merge(url string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if url == h.failFor {
		return errors.New("merge blocked")
	}
	h.merged = append(h.merged, url)
	return nil
}

func (h *fakeHub) FailedLog(PRCheck) string { return "FAIL TestThing" }

type fakeNative struct {
	version string
	up      bool
	screen  string
	sent    []string
}

func (n *fakeNative) Version() string                     { return n.version }
func (n *fakeNative) Up() bool                            { return n.up }
func (n *fakeNative) Open(_, _, _ string) (string, error) { return "w1:p1", nil }
func (n *fakeNative) Send(_, text string) error           { n.sent = append(n.sent, text); return nil }
func (n *fakeNative) Screen(string) (string, error)       { return n.screen, nil }

// doneGoal is a goal whose one part finished with a commit.
func doneGoal(t *testing.T, w *Work) (*Goal, string) {
	t.Helper()
	w.noShipKick = true
	_ = w.Store.SetSetting("verify", VerifySettings{On: false, MaxRounds: 3})
	goal, _ := w.Store.AddGoal("Build the whole thing", []string{"demo"}, "manual", "", "goal-1")
	started, _, err := w.StartGoal(goal.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, w.Agents, started[0].AgentID, func(a *Agent) bool { return a.Status == Waiting })
	feedUntil(t, w, func() bool { return must2(w.goalView(goal.ID)).State == "done" })
	return &goal, started[0].AgentID
}

func green(head string, review string) PRStatus {
	return PRStatus{State: "OPEN", HeadSHA: head, Mergeable: "MERGEABLE", ReviewDecision: review, Checks: []PRCheck{{Name: "test", State: "passing"}}}
}

func tick(t *testing.T, w *Work) *Ship {
	t.Helper()
	if err := w.ShipTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	ships, _ := w.Store.Ships()
	return &ships[0]
}

func TestAShippedGoalFixesItsFailureWaitsForApprovalAndMerges(t *testing.T) {
	w, _ := newWork(t)
	hub := &fakeHub{}
	w.Hub, w.Native = hub, &fakeNative{}
	goal, agent := doneGoal(t, w)

	ship, err := w.StartShip(context.Background(), goal.ID, "you")
	if err != nil || len(ship.Parts) != 1 || ship.Parts[0].Mode != "sindri" {
		t.Fatalf("got %+v %v", ship, err)
	}
	if hub.titles[0] != goal.Title || goal.Title == "" {
		t.Fatalf("the pull request is titled %q, not the goal's %q", hub.titles[0], goal.Title)
	}
	url := ship.Parts[0].URL
	if _, err := w.StartShip(context.Background(), goal.ID, "you"); err == nil {
		t.Fatalf("shipped the same goal twice")
	}

	hub.set(url, PRStatus{State: "OPEN", HeadSHA: "a1", Mergeable: "MERGEABLE", Checks: []PRCheck{{Name: "test", State: "failing", URL: "https://github.com/o/r/actions/runs/1/job/2"}}})
	s := tick(t, w)
	if s.Parts[0].Rounds != 1 || !s.Parts[0].Fixing || s.State != ShipShipping {
		t.Fatalf("the failure did not go back to the agent: %+v", s)
	}
	a := must2(w.Agents.Get(agent))
	if !strings.Contains(strings.Join(logTexts(a), "\n"), "FAIL TestThing") {
		t.Fatalf("the fix prompt lacks the log: %v", logTexts(a))
	}
	waitFor(t, w.Agents, agent, func(a *Agent) bool { return !busy(a.Status) })

	hub.set(url, green("a2", ""))
	if s = tick(t, w); s.State != ShipApproval {
		t.Fatalf("green without approval should wait: %+v", s)
	}
	if _, err := w.ApproveShip(goal.ID); err != nil {
		t.Fatal(err)
	}
	if s = tick(t, w); s.State != ShipShipped || len(hub.merged) != 1 {
		t.Fatalf("approved by you and green should merge: %+v %v", s, hub.merged)
	}
	view := must2(w.goalView(goal.ID))
	if view.Ship == nil || view.Ship.State != ShipShipped {
		t.Fatalf("the goal does not show its ship: %+v", view.Ship)
	}
}

func logTexts(a *Agent) []string {
	var texts []string
	for _, l := range a.Log {
		texts = append(texts, l.Text)
	}
	return texts
}

func TestAFreshHeadIsNotMergedOnItsFirstPass(t *testing.T) {
	w, _ := newWork(t)
	hub := &fakeHub{}
	w.Hub, w.Native = hub, &fakeNative{}
	goal, _ := doneGoal(t, w)
	ship, _ := w.StartShip(context.Background(), goal.ID, "you")
	hub.set(ship.Parts[0].URL, green("b1", "APPROVED"))
	if s := tick(t, w); s.State == ShipShipped || len(hub.merged) != 0 {
		t.Fatalf("merged a head seen once: %+v", s)
	}
	if s := tick(t, w); s.State != ShipShipped {
		t.Fatalf("did not merge a settled head: %+v", s)
	}
}

func TestShippingNeedsYouAfterItsRounds(t *testing.T) {
	w, _ := newWork(t)
	hub := &fakeHub{}
	w.Hub, w.Native = hub, &fakeNative{}
	_ = w.Store.SetSetting("ship", ShipSettings{MaxRounds: 0, Native: "off"})
	goal, _ := doneGoal(t, w)
	ship, _ := w.StartShip(context.Background(), goal.ID, "you")
	hub.set(ship.Parts[0].URL, PRStatus{State: "OPEN", HeadSHA: "a1", Mergeable: "CONFLICTING", Checks: []PRCheck{{Name: "test", State: "passing"}}})
	if s := tick(t, w); s.State != ShipNeedsYou || !strings.Contains(s.Note, "0 rounds") {
		t.Fatalf("got %+v", s)
	}
	if must2(w.goalView(goal.ID)).Next.Action != "answer" {
		t.Fatalf("the goal does not ask for you")
	}
}

func TestYourApprovalLastsOnlyForTheHeadYouApproved(t *testing.T) {
	w, _ := newWork(t)
	hub := &fakeHub{}
	w.Hub, w.Native = hub, &fakeNative{}
	goal, _ := doneGoal(t, w)
	ship, _ := w.StartShip(context.Background(), goal.ID, "you")
	url := ship.Parts[0].URL
	hub.set(url, green("c1", ""))
	tick(t, w)
	if _, err := w.ApproveShip(goal.ID); err != nil {
		t.Fatal(err)
	}
	hub.set(url, green("c2", "")) // a push after the approval
	tick(t, w)
	if s := tick(t, w); s.State != ShipApproval || len(hub.merged) != 0 {
		t.Fatalf("a new head merged on an old approval: %+v", s)
	}
}

func TestANativeShipThatStallsIsTakenOver(t *testing.T) {
	w, _ := newWork(t)
	w.Hub = &fakeHub{}
	p := &ShipPart{Repo: "a", URL: "u", Mode: "native", NativeState: "watching", HeadSHA: "h", FixedSHA: "h", AskedAt: 1}
	w.Hub.(*fakeHub).set("u", PRStatus{State: "OPEN", HeadSHA: "h", Mergeable: "MERGEABLE", Checks: []PRCheck{{Name: "t", State: "failing"}}})
	a := &Agent{ID: "x", Status: Done}
	w.Agents.mu.Lock()
	w.Agents.agents["x"] = a
	w.Agents.mu.Unlock()
	p.Agent = "x"
	if why := w.advancePart(&Ship{}, p, ShipSettings{MaxRounds: 3}); why != "" || p.Mode != "sindri" {
		t.Fatalf("got %q %+v", why, p)
	}
}

func TestAllOrNothingWaitsForEveryPullRequest(t *testing.T) {
	w, _ := newWork(t)
	hub := &fakeHub{}
	w.Hub = hub
	ship := &Ship{GoalID: 7, State: ShipShipping, Parts: []ShipPart{
		{Repo: "a", URL: "u1", Mode: "sindri", CI: "passing", Review: "approved", HeadSHA: "x", ReadySHA: "x"},
		{Repo: "b", URL: "u2", Mode: "sindri", CI: "pending", Review: "approved", HeadSHA: "y"},
	}}
	ready := 0
	for _, p := range ship.Parts {
		if w.partReady(p) {
			ready++
		}
	}
	if ready != 1 {
		t.Fatalf("ready %d", ready)
	}
	hub.failFor = "u2"
	ship.Parts[1].CI, ship.Parts[1].ReadySHA = "passing", "y"
	w.mergeAll(ship)
	if ship.State != ShipNeedsYou || !strings.Contains(ship.Note, "merged already: a") {
		t.Fatalf("a failed merge should say what merged: %+v", ship)
	}
}

func TestNativeShipProbeAndFallback(t *testing.T) {
	w, _ := newWork(t)
	native := &fakeNative{version: "2.1.300", up: true}
	w.Native = native
	if p := w.ProbeNative(); p.Use || !strings.Contains(p.Why, "older") {
		t.Fatalf("an old Claude went native: %+v", p)
	}
	native.version = "2.1.340"
	if p := w.ProbeNative(); !p.Use || !p.Trial {
		t.Fatalf("auto should try a new version: %+v", p)
	}
	_ = w.Store.SetSetting("ship", ShipSettings{MaxRounds: 3, Native: "allowlist", NativePermissionMode: "acceptEdits"})
	if p := w.ProbeNative(); p.Use {
		t.Fatalf("allowlist went native for an unlisted version: %+v", p)
	}
	_ = w.Store.SetSetting("ship", ShipSettings{MaxRounds: 3, Native: "auto", NativePermissionMode: "acceptEdits"})
	native.up = false
	if p := w.ProbeNative(); p.Use {
		t.Fatalf("went native without herdr: %+v", p)
	}
	native.up = true

	// A trial that /ship refuses falls back and remembers the version.
	w.Hub = &fakeHub{}
	goal, _ := doneGoal(t, w)
	ship, _ := w.StartShip(context.Background(), goal.ID, "you")
	if ship.Parts[0].Mode != "native" {
		t.Fatalf("a Claude part did not go native: %+v", ship.Parts[0])
	}
	tick(t, w) // opens the pane
	tick(t, w) // types /ship
	if len(native.sent) != 1 || native.sent[0] != "/ship "+ship.Parts[0].URL {
		t.Fatalf("typed %v", native.sent)
	}
	native.screen = "Nothing started. /ship starts only from a line that you type."
	w.Store.now = func() time.Time { return time.Now().Add(time.Minute) }
	s := tick(t, w)
	if s.Parts[0].Mode != "sindri" || s.Parts[0].NativeState != "refused" {
		t.Fatalf("did not fall back: %+v", s.Parts[0])
	}
	if p := w.ProbeNative(); p.Use || !strings.Contains(p.Why, "refused") {
		t.Fatalf("the refused version is still tried: %+v", p)
	}
}

func TestNativeShipThatStartsIsAllowlisted(t *testing.T) {
	w, _ := newWork(t)
	native := &fakeNative{version: "2.1.340", up: true, screen: "Opened PR. Watching checks…"}
	w.Native, w.Hub = native, &fakeHub{}
	goal, _ := doneGoal(t, w)
	_, _ = w.StartShip(context.Background(), goal.ID, "you")
	tick(t, w)
	tick(t, w)
	w.Store.now = func() time.Time { return time.Now().Add(time.Minute) }
	if s := tick(t, w); s.Parts[0].NativeState != "watching" {
		t.Fatalf("got %+v", s.Parts[0])
	}
	if p := w.ProbeNative(); !p.Use || p.Trial {
		t.Fatalf("a working version is not on the allowlist: %+v", p)
	}
}

func TestParsePR(t *testing.T) {
	data := `{"state":"OPEN","headRefOid":"abc","mergeable":"MERGEABLE","reviewDecision":"",
	 "statusCheckRollup":[
	  {"__typename":"CheckRun","name":"test","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"u"},
	  {"__typename":"CheckRun","name":"lint","status":"IN_PROGRESS","conclusion":""},
	  {"__typename":"StatusContext","context":"ci/x","state":"FAILURE","targetUrl":"t"}],
	 "reviews":[{"author":{"login":"bo"},"state":"CHANGES_REQUESTED","body":"no"},{"author":{"login":"bo"},"state":"APPROVED","body":""}]}`
	s, err := ParsePR([]byte(data))
	if err != nil || len(s.Checks) != 3 || s.Checks[1].State != "pending" || s.Checks[2].Name != "ci/x" || s.CI() != "failing" {
		t.Fatalf("got %+v %v", s, err)
	}
	if s.Review() != "approved" {
		t.Fatalf("the newest review counts: %s", s.Review())
	}
	if (PRStatus{}).CI() != "passing" || (PRStatus{ReviewDecision: "REVIEW_REQUIRED"}).Review() != "waiting" {
		t.Fatalf("defaults")
	}
}

func TestVersionAtLeast(t *testing.T) {
	for _, c := range []struct {
		v, min string
		ok     bool
	}{{"2.1.331", "2.1.331", true}, {"2.1.4000", "2.1.331", true}, {"2.1.330", "2.1.331", false}, {"3.0.0", "2.1.331", true}, {"2.0.999", "2.1.0", false}} {
		if VersionAtLeast(c.v, c.min) != c.ok {
			t.Errorf("%s >= %s: want %v", c.v, c.min, c.ok)
		}
	}
}

func TestOnlyGitHubActionsRunsHaveTheirLogsRead(t *testing.T) {
	for url, want := range map[string]bool{
		"https://github.com/o/r/actions/runs/12/job/34":       true,
		"https://github.com/o/r/actions/runs/12":              true,
		"https://evil.example/github.com/o/r/actions/runs/12": false,
		"https://github.com.evil.example/o/r/actions/runs/12": false,
		"https://github.com/o/r/actions/runs/12x":             false,
	} {
		if got := actionsRun.MatchString(url); got != want {
			t.Errorf("%s: got %v, want %v", url, got, want)
		}
	}
}
