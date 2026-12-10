package sindri

import (
	"strings"
	"testing"
)

func TestAWorktreeIsCutFromTheDefaultBranchWhateverTheCheckoutIsOn(t *testing.T) {
	repo := t.TempDir()
	gitIn(t, repo, "init", "-b", "main")
	gitIn(t, repo, "commit", "--allow-empty", "-m", "first")
	mainTip, _ := tryGit(repo, "rev-parse", "--short", "main")
	gitIn(t, repo, "checkout", "-b", "feature")
	gitIn(t, repo, "commit", "--allow-empty", "-m", "feature work")

	w, err := CreateWorktree(repo, t.TempDir(), "goal", "goal")
	if err != nil {
		t.Fatal(err)
	}
	if w.Base != "main" || w.BaseCommit != mainTip {
		t.Fatalf("cut from %s (%s), want main (%s)", w.Base, w.BaseCommit, mainTip)
	}
	if log, _ := tryGit(repo, "log", "--format=%s", w.Branch); strings.Contains(log, "feature work") {
		t.Fatalf("the branch holds the feature branch's commit:\n%s", log)
	}
	review, err := w.ReviewOf("")
	if err != nil {
		t.Fatal(err)
	}
	if review.DefaultBranch != "" {
		t.Fatalf("a branch cut from main is flagged as off %s", review.DefaultBranch)
	}

	w.Base = "feature"
	review, err = w.ReviewOf("")
	if err != nil {
		t.Fatal(err)
	}
	if review.DefaultBranch != "main" {
		t.Fatalf("a branch based on feature is not flagged: %q", review.DefaultBranch)
	}
}
