package sindri

import (
	"os"
	"testing"
)

// A pull request merged on GitHub lands the goal even when your checkout of
// main has local changes, so it cannot be fast-forwarded to origin.
func TestABranchMergedOnOriginIsLandedWhileLocalMainIsBehind(t *testing.T) {
	origin := t.TempDir()
	gitIn(t, origin, "init", "-b", "main")
	if err := os.WriteFile(origin+"/a.txt", []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, origin, "add", "a.txt")
	gitIn(t, origin, "commit", "-m", "first")

	repo := t.TempDir()
	gitIn(t, repo, "clone", origin, ".")
	start, _ := tryGit(repo, "rev-parse", "HEAD")
	gitIn(t, repo, "checkout", "-b", "agent/x")
	gitIn(t, repo, "commit", "--allow-empty", "-m", "agent work")
	gitIn(t, repo, "push", "origin", "agent/x")
	gitIn(t, repo, "checkout", "main")
	w := &Worktree{Repo: repo, Branch: "agent/x", Base: "main", BaseCommit: start}
	if w.IsLanded() {
		t.Fatal("landed before any merge")
	}

	// GitHub merges the pull request; your main has an edit of its own.
	gitIn(t, origin, "merge", "--no-ff", "agent/x", "-m", "Merge pull request #1")
	if err := os.WriteFile(repo+"/a.txt", []byte("yours\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	syncBase(w)
	if gitOK(repo, "merge-base", "--is-ancestor", "agent/x", "main") {
		t.Fatal("local main moved over your uncommitted change")
	}
	if !w.IsLanded() {
		t.Fatal("a branch merged on origin did not read as landed")
	}
}
