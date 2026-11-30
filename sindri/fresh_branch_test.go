package sindri

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A follow-up after the branch merged and its worktree was removed (with a
// dev server's build output left in the folder) gets a fresh branch from main,
// so its new commits show for review instead of landing nowhere.
func TestAFollowUpAfterAMergeCutsAFreshBranch(t *testing.T) {
	m, repo := setup(t)
	a, err := m.Start(StartRequest{Cwd: "demo", Prompt: "change the work file", Worktree: true})
	if err != nil {
		t.Fatal(err)
	}
	a = waitFor(t, m, a.ID, func(a *Agent) bool { return a.Status == Waiting })
	if _, err := m.Merge(a.ID); err != nil {
		t.Fatal(err)
	}
	m.close(a.ID)
	a = waitFor(t, m, a.ID, func(a *Agent) bool { return !busy(a.Status) })
	if _, err := m.RemoveWorktree(a.ID, false); err != nil {
		t.Fatal(err)
	}
	path, branch := a.Worktree.Path, a.Worktree.Branch
	if err := os.MkdirAll(filepath.Join(path, ".nuxt"), 0o755); err != nil {
		t.Fatal(err)
	}
	main, _ := tryGit(repo, "rev-parse", "--short", "main")

	if _, err := m.Prompt(a.ID, "one more thing", nil, false); err != nil {
		t.Fatal(err)
	}
	a = waitFor(t, m, a.ID, func(a *Agent) bool { return a.Status == Waiting && a.NumTurns == 2 })
	if !a.Worktree.Usable() || a.Worktree.Branch != branch || a.Worktree.BaseCommit != main || a.MergedAt != 0 {
		t.Fatalf("got %+v merged at %d", a.Worktree, a.MergedAt)
	}
	if exists(filepath.Join(path, ".nuxt")) {
		t.Fatalf("the leftover build output is still there")
	}
	if a.Worktree.IsLanded() || !a.Worktree.HasUnmergedCommits() {
		t.Fatalf("the follow-up's commit is not up for review")
	}
	if !strings.Contains(promptsOf(a), "cut "+branch+" again from main") {
		t.Fatalf("log: %+v", a.Log)
	}
}

func promptsOf(a *Agent) string {
	var all []string
	for _, entry := range a.Log {
		all = append(all, entry.Text)
	}
	return strings.Join(all, "\n")
}
