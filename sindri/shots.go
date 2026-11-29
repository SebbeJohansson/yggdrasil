package sindri

// Pictures in pull requests. When a goal ships, each part's before and after
// screenshots are pushed to the repo's sindri-shots branch, which holds only
// pictures and never merges, and the pull request's description gets a
// before/after table linking them. The branch is written with git's plumbing
// (a temporary index, write-tree, commit-tree), so no checkout changes.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// ShotsBranch holds the pictures pull requests show.
const ShotsBranch = "sindri-shots"

// gitEnv runs git with extra environment, for a temporary index.
func gitEnv(dir string, env []string, args ...string) (string, error) {
	command := exec.Command("git", append([]string{"-C", dir}, args...)...)
	command.Env = append(os.Environ(), env...)
	out, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// PublishShots pushes a part's pictures to ShotsBranch under
// goal-<goal>/<repo>/ and returns the description section showing them; ""
// when there are none, or slug (the repo's owner/name on GitHub) is "".
func PublishShots(wt *Worktree, slug string, goal int64, repo, dir string, shots []Screenshot) (string, error) {
	if len(shots) == 0 || slug == "" {
		return "", nil
	}
	index := filepath.Join(os.TempDir(), fmt.Sprintf("sindri-shots-%d-%d.index", goal, os.Getpid()))
	defer os.Remove(index)
	env := []string{"GIT_INDEX_FILE=" + index}
	parent := ""
	if _, ok := tryGit(wt.Repo, "fetch", "origin", "+refs/heads/"+ShotsBranch+":refs/sindri/"+ShotsBranch); ok {
		parent, _ = tryGit(wt.Repo, "rev-parse", "--verify", "refs/sindri/"+ShotsBranch)
	}
	if parent != "" {
		if _, err := gitEnv(wt.Repo, env, "read-tree", parent); err != nil {
			return "", err
		}
	} else if _, err := gitEnv(wt.Repo, env, "read-tree", "--empty"); err != nil {
		return "", err
	}
	prefix := fmt.Sprintf("goal-%d/%s/", goal, strings.Trim(notSlug.ReplaceAllString(strings.ToLower(repo), "-"), "-"))
	paths := map[string]string{} // name → path in the branch
	for _, s := range shots {
		blob, err := gitEnv(wt.Repo, nil, "hash-object", "-w", filepath.Join(dir, s.Name))
		if err != nil {
			return "", err
		}
		path := prefix + s.Name
		if _, err := gitEnv(wt.Repo, env, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+path); err != nil {
			return "", err
		}
		paths[s.Name] = path
	}
	tree, err := gitEnv(wt.Repo, env, "write-tree")
	if err != nil {
		return "", err
	}
	args := []string{"commit-tree", tree, "-m", fmt.Sprintf("Pictures for goal %d in %s", goal, repo)}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	commit, err := gitEnv(wt.Repo, nil, args...)
	if err != nil {
		return "", err
	}
	if _, err := git(wt.Repo, "push", "origin", commit+":refs/heads/"+ShotsBranch); err != nil {
		return "", fmt.Errorf("could not push the pictures: %s", firstLine(err))
	}
	return ShotsTable(slug, commit, shots, paths), nil
}

// ShotsTable is the before/after table for a pull request, the pictures
// pinned to the commit that holds them, so later pushes never change them.
func ShotsTable(slug, commit string, shots []Screenshot, paths map[string]string) string {
	type pair struct{ before, after string }
	views := map[string]*pair{}
	for _, s := range shots {
		p := views[s.View]
		if p == nil {
			p = &pair{}
			views[s.View] = p
		}
		url := fmt.Sprintf("https://github.com/%s/blob/%s/%s?raw=true", slug, commit, paths[s.Name])
		if s.Before {
			p.before = url
		} else {
			p.after = url
		}
	}
	names := make([]string, 0, len(views))
	for name := range views {
		names = append(names, name)
	}
	sort.Strings(names)
	cell := func(url string) string {
		if url == "" {
			return "—"
		}
		return "![](" + url + ")"
	}
	lines := []string{"## Before and after", "", "| View | Before | After |", "| --- | --- | --- |"}
	for _, name := range names {
		lines = append(lines, fmt.Sprintf("| `%s` | %s | %s |", name, cell(views[name].before), cell(views[name].after)))
	}
	return strings.Join(lines, "\n")
}
