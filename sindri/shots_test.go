package sindri

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPicturesGoToTheShotsBranchAndIntoATable(t *testing.T) {
	_, repo := setup(t)
	bare := filepath.Join(t.TempDir(), "origin.git")
	for _, args := range [][]string{{"init", "-q", "--bare", bare}, {"-C", repo, "remote", "add", "origin", bare}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	dir := t.TempDir()
	for _, name := range []string{"home-desktop.png", "home-desktop.before.png", "new-phone.png"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wt := &Worktree{Repo: repo}
	table, err := PublishShots(wt, "o/r", 4, "demo", dir, ListScreenshots(dir, "a1"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := exec.Command("git", "-C", bare, "ls-tree", "-r", "--name-only", ShotsBranch).Output()
	if err != nil || !strings.Contains(string(files), "goal-4/demo/home-desktop.before.png") {
		t.Fatalf("the branch holds %q %v", files, err)
	}
	if !strings.Contains(table, "| `home-desktop` | ![](https://github.com/o/r/blob/") || !strings.Contains(table, "| `new-phone` | — |") {
		t.Fatalf("got %s", table)
	}
	// A second goal adds to the branch instead of replacing it.
	if _, err := PublishShots(wt, "o/r", 5, "demo", dir, ListScreenshots(dir, "a1")); err != nil {
		t.Fatal(err)
	}
	files, _ = exec.Command("git", "-C", bare, "ls-tree", "-r", "--name-only", ShotsBranch).Output()
	if !strings.Contains(string(files), "goal-4/") || !strings.Contains(string(files), "goal-5/") {
		t.Fatalf("the second push lost the first: %s", files)
	}
	if table, _ := PublishShots(wt, "", 6, "demo", dir, ListScreenshots(dir, "a1")); table != "" {
		t.Fatalf("published for a repo not on GitHub")
	}
}

func TestMissingBefore(t *testing.T) {
	shots := []Screenshot{{Name: "a-desktop.png", View: "a-desktop"}, {Name: "a-desktop.before.png", View: "a-desktop", Before: true}, {Name: "b-phone.png", View: "b-phone"}}
	if got := MissingBefore(shots); len(got) != 1 || got[0] != "b-phone.png" {
		t.Fatalf("got %v", got)
	}
}

func TestScreenshotPromptNamesTheTask(t *testing.T) {
	prompt := ScreenshotPrompt("agent/x", "main", "/tmp/shots", "fix the menu on small screens")
	if !strings.Contains(prompt, `Its task: "fix the menu on small screens"`) {
		t.Fatalf("the task is missing from the prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "desktop 1440x900 as `<view>-desktop.png` and phone") {
		t.Fatal("the prompt still asks for both sizes every time")
	}
	if strings.Contains(ScreenshotPrompt("agent/x", "main", "/tmp/shots", " "), "Its task") {
		t.Fatal("an empty task is named")
	}
}
