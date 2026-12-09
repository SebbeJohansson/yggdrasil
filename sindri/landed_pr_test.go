package sindri

import (
	"os"
	"testing"
	"time"
)

// prRepo is a clone whose agent/x branch has one pushed commit, and origin's
// main has that work squashed into a commit of its own, as GitHub's squash
// merge leaves it.
func prRepo(t *testing.T) (w *Worktree, head string) {
	t.Helper()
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
	if err := os.WriteFile(repo+"/b.txt", []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "b.txt")
	gitIn(t, repo, "commit", "-m", "agent work")
	gitIn(t, repo, "push", "origin", "agent/x")
	gitIn(t, repo, "checkout", "main")
	head, _ = tryGit(repo, "rev-parse", "agent/x")

	gitIn(t, origin, "merge", "--squash", "agent/x")
	gitIn(t, origin, "commit", "-m", "Agent work (#1)")
	gitIn(t, repo, "fetch", "origin")
	return &Worktree{Repo: repo, Branch: "agent/x", Base: "main", BaseCommit: start}, head
}

// seenPullRequest puts a pull request in the cache, as gh would have said it.
func seenPullRequest(w *Worktree, pr *BranchPullRequest) {
	pullRequests.Lock()
	pullRequests.byBranch[w.pullRequestKey()] = pullRequestSeen{at: time.Now(), pr: pr}
	pullRequests.Unlock()
}

func TestASquashMergedPullRequestLandsTheBranch(t *testing.T) {
	w, head := prRepo(t)
	if w.IsLanded() {
		t.Fatal("landed before GitHub said the pull request merged")
	}
	seenPullRequest(w, &BranchPullRequest{URL: "https://github.com/me/app/pull/1", Number: 1, State: "merged", Head: head})
	pr, changed := w.FollowPullRequest()
	if !changed || w.PRHead != head || pr.After != 0 {
		t.Fatalf("changed=%v prHead=%q after=%d, want the head noted and nothing after it", changed, w.PRHead, pr.After)
	}
	if !w.IsLanded() {
		t.Fatal("a squash-merged branch did not read as landed")
	}
	review, err := w.ReviewOf("")
	if err != nil {
		t.Fatal(err)
	}
	if !review.Merged {
		t.Fatal("the review did not read a squash-merged branch as merged")
	}
}

func TestCommitsAfterAMergedPullRequestAreFollowUpWork(t *testing.T) {
	w, head := prRepo(t)
	path := t.TempDir() + "/wt"
	gitIn(t, w.Repo, "worktree", "add", path, "agent/x")
	gitIn(t, path, "commit", "--allow-empty", "-m", "later work")
	gitIn(t, path, "commit", "--allow-empty", "-m", "more later work")

	seenPullRequest(w, &BranchPullRequest{URL: "https://github.com/me/app/pull/1", Number: 1, State: "merged", Head: head})
	pr, changed := w.FollowPullRequest()
	if changed || w.PRHead != "" {
		t.Fatalf("changed=%v prHead=%q: the branch moved on, so the pull request's head must not land it", changed, w.PRHead)
	}
	if pr.After != 2 {
		t.Fatalf("after=%d, want the 2 commits made after the merge", pr.After)
	}
	if w.IsLanded() {
		t.Fatal("a branch with work after its merged pull request read as landed")
	}
}
