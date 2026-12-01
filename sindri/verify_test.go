package sindri

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// checkedGoal is a finished goal waiting for its fresh check, with a fake
// checker that answers verdict and, with fix, commits a fix first.
func checkedGoal(t *testing.T, verdict string, fix bool) (*Work, *Goal, string, *[]StartRequest) {
	t.Helper()
	w, _ := newWork(t)
	w.noShipKick = true
	goal, _ := w.Store.AddGoal("Build the whole thing", []string{"demo"}, "manual", "", "goal-1")
	started, _, err := w.StartGoal(goal.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, w.Agents, started[0].AgentID, func(a *Agent) bool { return a.Status == Waiting })
	feedUntil(t, w, func() bool { return must2(w.goalView(goal.ID)).State == "verifying" })
	var calls []StartRequest
	w.startChecker = func(r StartRequest) (*Agent, error) {
		calls = append(calls, r)
		if fix {
			dir := filepath.Join(r.Cwd, "demo")
			if err := os.WriteFile(filepath.Join(dir, "fix.txt"), []byte("fix\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"add", "fix.txt"}, {"commit", "-qm", "Fix a missed string"}} {
				if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v %s", args, err, out)
				}
			}
		}
		a := &Agent{ID: newID(), Status: Done, Result: verdict, Cwd: r.Cwd}
		w.Agents.mu.Lock()
		w.Agents.agents[a.ID] = a
		w.Agents.mu.Unlock()
		return a, nil
	}
	return w, &goal, started[0].AgentID, &calls
}

func verifyTick(t *testing.T, w *Work) {
	t.Helper()
	if err := w.VerifyTick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

const passing = "All checked.\nVERDICT\n" + `{"pass": true, "requirements": [{"text": "a work file", "met": true, "repo": "demo"}], "fixed": ["a missed string"]}`

func TestAFinishedGoalIsDoneOnlyOnceAFreshCheckPasses(t *testing.T) {
	w, goal, agent, calls := checkedGoal(t, passing, true)
	if _, err := w.StartShip(context.Background(), goal.ID, "you"); err == nil || !strings.Contains(err.Error(), "fresh agent") {
		t.Fatalf("shipped before the check: %v", err)
	}
	verifyTick(t, w)
	if len(*calls) != 1 || !strings.Contains((*calls)[0].Prompt, "VERDICT") || (*calls)[0].Engine != "claude" {
		t.Fatalf("no checking agent: %+v", *calls)
	}
	check := must2(w.Store.GoalCheck(goal.ID))
	if check.State != CheckRunning || !exists(filepath.Join(check.Dir, "demo")) {
		t.Fatalf("got %+v", check)
	}
	verifyTick(t, w)
	view := must2(w.goalView(goal.ID))
	if view.State != "done" || view.Check == nil || view.Check.State != CheckPassed {
		t.Fatalf("a passed check did not make it done: %s %+v", view.State, view.Check)
	}
	if exists(check.Dir) {
		t.Fatalf("the check's worktrees are still there")
	}
	a := must2(w.Agents.Get(agent))
	if !exists(filepath.Join(a.Worktree.Path, "fix.txt")) {
		t.Fatalf("the checker's fix did not land on the part's branch")
	}
	if len(*calls) != 1 {
		t.Fatalf("checked again after passing")
	}
}

func TestAFailedCheckGoesBackToItsPart(t *testing.T) {
	verdict := "VERDICT\n" + `{"pass": false, "requirements": [{"text": "a settings page", "met": false, "repo": "demo", "why": "not there"}],
	 "sendBack": [{"repo": "demo", "missing": ["add the settings page"]}], "visual": ["the header overflows on phone"]}`
	w, goal, agent, _ := checkedGoal(t, verdict, false)
	verifyTick(t, w)
	verifyTick(t, w)
	check := must2(w.Store.GoalCheck(goal.ID))
	if check.State != CheckFailed || check.Round != 1 {
		t.Fatalf("got %+v", check)
	}
	text := strings.Join(logTexts(must2(w.Agents.Get(agent))), "\n")
	if !strings.Contains(text, "add the settings page") || !strings.Contains(text, "header overflows") {
		t.Fatalf("the part was not told: %s", text)
	}
	// The part works on what it was sent back; let that turn end before the temp repo is removed.
	waitFor(t, w.Agents, agent, func(a *Agent) bool { return !busy(a.Status) })
}

func TestAGoalNeedsYouWhenItsChecksRunOut(t *testing.T) {
	verdict := "VERDICT\n" + `{"pass": false, "requirements": [{"text": "x", "met": false}], "sendBack": [{"repo": "demo", "missing": ["x"]}]}`
	w, goal, _, _ := checkedGoal(t, verdict, false)
	_ = w.Store.SetSetting("verify", VerifySettings{On: true, MaxRounds: 0})
	verifyTick(t, w)
	verifyTick(t, w)
	view := must2(w.goalView(goal.ID))
	if view.State != "needs-you" || view.Next.Action != "answer" || !strings.Contains(view.Next.Text, "goal check") {
		t.Fatalf("got %s %+v", view.State, view.Next)
	}
	// You can still ship past it.
	w.Hub, w.Native = &fakeHub{}, &fakeNative{}
	if _, err := w.StartShip(context.Background(), goal.ID, "you"); err == nil {
		t.Fatalf("shipped past a failed check without force")
	}
	if _, err := w.StartShip(context.Background(), goal.ID, "you", true); err != nil {
		t.Fatalf("force did not ship past the check: %v", err)
	}
}

func TestACheckWithoutAVerdictNeedsYou(t *testing.T) {
	w, goal, _, _ := checkedGoal(t, "I looked around.", false)
	verifyTick(t, w)
	verifyTick(t, w)
	if check := must2(w.Store.GoalCheck(goal.ID)); check.State != CheckNeedsYou || !strings.Contains(check.Note, "no verdict") {
		t.Fatalf("got %+v", check)
	}
}

func TestReadVerdict(t *testing.T) {
	v, err := ReadVerdict("text\nVERDICT\n```json\n" + `{"pass": true, "requirements": [{"text": "a", "met": false}]}` + "\n```")
	if err != nil || v.Pass {
		t.Fatalf("an unmet requirement must fail: %+v %v", v, err)
	}
	if _, err := ReadVerdict("no verdict here"); err == nil {
		t.Fatalf("read a verdict from nothing")
	}
	if v, _ := ReadVerdict(passing); !v.Pass || len(v.Fixed) != 1 {
		t.Fatalf("got %+v", v)
	}
}

func TestAGoalBranchMergesOnlyOnceACheckPassedOnIt(t *testing.T) {
	w, _, agent, _ := checkedGoal(t, passing, false)
	if err := w.MergeGate(agent, false); err == nil || !strings.Contains(err.Error(), "not been checked") {
		t.Fatalf("merged before any check: %v", err)
	}
	held := &Review{BranchExists: true, Commits: []Commit{{Hash: "a"}}}
	if w.annotate(held, agent); held.Held == nil || !held.Held.CanForce || held.Asked == "" {
		t.Fatalf("the review did not say the check holds it: %+v", held)
	}
	verifyTick(t, w)
	if err := w.MergeGate(agent, true); err == nil || !strings.Contains(err.Error(), "being checked") {
		t.Fatalf("forced past a running check: %v", err)
	}
	held.Held = nil
	if w.annotate(held, agent); held.Held == nil || held.Held.CanForce {
		t.Fatalf("a running check cannot be forced: %+v", held.Held)
	}
	verifyTick(t, w)
	if err := w.MergeGate(agent, false); err != nil {
		t.Fatalf("a passed check did not let it merge: %v", err)
	}

	// A new commit after the check needs a fresh one, or force.
	a := must2(w.Agents.Get(agent))
	if err := os.WriteFile(filepath.Join(a.Worktree.Path, "late.txt"), []byte("late\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "late.txt"}, {"commit", "-qm", "A late change"}} {
		if out, err := exec.Command("git", append([]string{"-C", a.Worktree.Path}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := w.MergeGate(agent, false); err == nil || !strings.Contains(err.Error(), "not on this commit") {
		t.Fatalf("merged a commit the check never saw: %v", err)
	}
	if err := w.MergeGate(agent, true); err != nil {
		t.Fatalf("merge anyway was refused: %v", err)
	}
	if err := w.MergeGate("not-a-goal-agent", false); err != nil {
		t.Fatalf("gated a branch outside any goal: %v", err)
	}
}

func TestMergingOnePartKeepsTheCheckOnTheRest(t *testing.T) {
	check := &GoalCheck{State: CheckPassed, Signature: "api@aaa,app@bbb,web@ccc"}
	if !covers(check, "app@bbb,web@ccc") {
		t.Fatalf("merging api made the rest need a new check")
	}
	if covers(check, "app@bbb,web@ddd") {
		t.Fatalf("a new commit on web still counts as checked")
	}
}

// commitIn commits a new file in dir.
func commitIn(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", name}, {"commit", "-qm", "Add " + name}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
}

func TestAPartMergedPastTheCheckIsCheckedOnceMerged(t *testing.T) {
	w, goal, agent, calls := checkedGoal(t, passing, false)
	verifyTick(t, w)
	verifyTick(t, w)
	commitIn(t, must2(w.Agents.Get(agent)).Worktree.Path, "late.txt")
	if _, err := w.Agents.Merge(agent); err != nil {
		t.Fatal(err)
	}
	verifyTick(t, w)
	if len(*calls) != 2 || !strings.Contains((*calls)[1].Prompt, "is merged") {
		t.Fatalf("no check of the merged code: %d calls", len(*calls))
	}
	check := must2(w.Store.GoalCheck(goal.ID))
	if !check.AfterMerge || check.State != CheckRunning || !exists(filepath.Join(check.Dir, "demo", "late.txt")) {
		t.Fatalf("got %+v", check)
	}
	if view := must2(w.goalView(goal.ID)); view.State != "merged" || !strings.Contains(view.Next.Text, "merged code") {
		t.Fatalf("got %s %+v", view.State, view.Next)
	}
	verifyTick(t, w)
	if check := must2(w.Store.GoalCheck(goal.ID)); check.State != CheckPassed || exists(check.Dir) {
		t.Fatalf("got %+v", check)
	}
	verifyTick(t, w)
	if len(*calls) != 2 {
		t.Fatalf("checked the merged code again")
	}
}

func TestAMergedCheckThatFailsNeedsYou(t *testing.T) {
	failing := "VERDICT\n" + `{"pass": false, "requirements": [{"text": "a work file", "met": false, "repo": "demo", "why": "gone"}]}`
	w, goal, agent, _ := checkedGoal(t, failing, false)
	_ = w.Store.SetSetting("verifyMergedBefore", []int64{}) // merged now, not before Sindri noted merges
	if _, err := w.Agents.Merge(agent); err != nil {
		t.Fatal(err)
	}
	verifyTick(t, w)
	verifyTick(t, w)
	view := must2(w.goalView(goal.ID))
	if view.Check == nil || view.Check.State != CheckNeedsYou || view.Next.Action != "answer" || !strings.Contains(view.Next.Text, "a work file") {
		t.Fatalf("got %s %+v %+v", view.State, view.Next, view.Check)
	}
}

func TestAPartMergedAsCheckedIsNotCheckedAgain(t *testing.T) {
	w, goal, agent, calls := checkedGoal(t, passing, false)
	verifyTick(t, w)
	verifyTick(t, w)
	if _, err := w.Agents.Merge(agent); err != nil {
		t.Fatal(err)
	}
	verifyTick(t, w)
	verifyTick(t, w)
	check := must2(w.Store.GoalCheck(goal.ID))
	if len(*calls) != 1 || check.AfterMerge || len(check.Merged) != 1 || !check.Merged[0].Checked {
		t.Fatalf("got %d calls, %+v", len(*calls), check)
	}
}

func TestAClosedGoalStillNamesItsCheckingAgent(t *testing.T) {
	w, goal, _, _ := checkedGoal(t, passing, false)
	verifyTick(t, w)
	verifyTick(t, w)
	check := must2(w.Store.GoalCheck(goal.ID))
	if _, err := w.CloseGoal(goal.ID); err != nil {
		t.Fatal(err)
	}
	view := must2(w.goalView(goal.ID))
	if view.State != "closed" || view.Check == nil || view.Check.Agent == "" || view.Check.Agent != check.Agent {
		t.Fatalf("the closed goal lost its checking agent: %s %+v", view.State, view.Check)
	}
}
