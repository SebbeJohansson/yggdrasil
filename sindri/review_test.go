package sindri

import (
	"slices"
	"strings"
	"testing"
)

func TestADiffKeepsWholeFilesAndNamesTheRest(t *testing.T) {
	file := func(path string, size int) string {
		return "diff --git a/" + path + " b/" + path + "\n@@ -0,0 +1 @@\n+" + strings.Repeat("x", size) + "\n"
	}
	diff := file("huge.go", 900) + file("web/yarn.lock", diffGenerated) + file("small.go", 10) + file("go.sum", 10)
	out, omitted := fitDiff(diff, 500)
	want := []Omitted{{"huge.go", "too long"}, {"web/yarn.lock", "generated"}}
	if !slices.Equal(omitted, want) {
		t.Fatalf("omitted %+v", omitted)
	}
	kept := "diff --git a/huge.go b/huge.go\ndiff --git a/web/yarn.lock b/web/yarn.lock\n" + file("small.go", 10) + file("go.sum", 10)
	if out != kept {
		t.Fatalf("got %q", out)
	}
	if out, omitted := fitDiff("", 500); out != "" || omitted != nil {
		t.Fatalf("empty: %q %v", out, omitted)
	}
}

func TestAReviewSaysWhatTheAgentLeftOut(t *testing.T) {
	said := "Added the button. Tests pass.\nNot done: the phone, which needs a release\n- **Not done:** the docs"
	a := &Agent{Label: "demo: add a button", Status: Waiting, Result: said, Check: &CheckSummary{Status: "passed", Head: "old", Command: "npm run test"}}
	r := &Review{BranchExists: true, Head: "new"}
	r.describe(a)
	if r.Asked != "add a button" || r.Report != said || !slices.Equal(r.NotDone, []string{"the phone, which needs a release", "the docs"}) {
		t.Fatalf("got %+v", r)
	}
	if r.Tests == nil || r.Tests.Current || r.Tests.Status != "passed" {
		t.Fatalf("tests: %+v", r.Tests)
	}
	a.Status = Working
	r = &Review{}
	r.describe(a)
	if r.Report != "" || r.NotDone != nil || r.Tests != nil {
		t.Fatalf("while it works: %+v", r)
	}
}

func TestAReviewSaysTheBaseMovedOn(t *testing.T) {
	m, repo := setup(t)
	a, err := m.Start(StartRequest{Cwd: "demo", Prompt: "change the work file", Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, a.ID, func(a *Agent) bool { return a.Status == Waiting })
	if _, err := git(repo, "commit", "-q", "--allow-empty", "-m", "Move on"); err != nil {
		t.Fatal(err)
	}
	result, err := m.Review(a.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	r := result.(*Review)
	if r.Behind != 1 || r.Head == "" || r.Report != "Committed. Should I merge it?" || !strings.Contains(r.Diff, "+change") {
		t.Fatalf("got %+v", r)
	}
}

func TestReviewPullRequestIsRememberedOnceOpened(t *testing.T) {
	w := &Worktree{Repo: t.TempDir(), Branch: "agent/x"}
	w.rememberPullRequest("https://github.com/me/app/pull/12")
	pr := w.PullRequestOf()
	if pr == nil || pr.Number != 12 || pr.State != "open" || pr.URL != "https://github.com/me/app/pull/12" {
		t.Fatalf("pull request = %+v", pr)
	}
	for gh, want := range map[string]string{"OPEN": "open", "MERGED": "merged", "CLOSED": "closed"} {
		if got := pullRequestState(gh); got != want {
			t.Errorf("pullRequestState(%q) = %q, want %q", gh, got, want)
		}
	}
}
