package sindri

// Building a review. Its git calls run at the same time where one does not
// need another's answer, and the costly part (commits, conflicts, files and
// diff) is kept per branch while the branch, its base and the remote base
// stay on the same commits, so opening a review again reads only what can
// change without a commit: the worktree's and the checkout's status.

import (
	"slices"
	"strings"
	"sync"
)

// reviewsKept bounds the reviews kept; past it, all are dropped.
const reviewsKept = 64

// branchPart is the part of a review read from commits alone.
type branchPart struct {
	BranchExists  bool
	Merged        bool
	Conflicts     []string
	Commits       []Commit
	Files         []FileChange
	Commit        *Commit
	Diff          string
	DiffTruncated bool
	Omitted       []Omitted
	Head          string
	Behind        int
	// Gone is a branch gone and never merged here: nothing else to read.
	Gone bool
}

type keptReview struct {
	key  string
	part *branchPart
}

var reviews = struct {
	sync.Mutex
	kept map[string]keptReview
}{kept: map[string]keptReview{}}

// together runs steps at the same time and waits for them.
func together(steps ...func()) {
	var group sync.WaitGroup
	for _, step := range steps {
		group.Add(1)
		go func() { defer group.Done(); step() }()
	}
	group.Wait()
}

// tip is a ref's commit, in full and short.
type tip struct{ full, short string }

// tips is the commits of the branch, base and the remote's base, in one call.
func (w *Worktree) tips() (branch, base, remote *tip) {
	names := map[string]**tip{"refs/heads/" + w.Branch: &branch, "refs/heads/" + w.Base: &base, "refs/remotes/origin/" + w.Base: &remote}
	out, _ := tryGit(w.Repo, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(objectname:short)",
		"refs/heads/"+w.Branch, "refs/heads/"+w.Base, "refs/remotes/origin/"+w.Base)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(line, "\x00")
		if len(fields) != 3 {
			continue
		}
		if slot, ok := names[fields[0]]; ok {
			*slot = &tip{full: fields[1], short: fields[2]}
		}
	}
	return branch, base, remote
}

func (w *Worktree) ReviewOf(commitHash string) (*Review, error) {
	review := &Review{Repo: w.Repo, Path: w.Path, Branch: w.Branch, Base: w.Base, BaseCommit: w.BaseCommit,
		WorktreeExists: exists(w.Path), Conflicts: []string{}, Commits: []Commit{}, Files: []FileChange{}}
	var part *branchPart
	var err error
	together(
		func() { review.Uncommitted = w.uncommitted() },
		func() { review.Checkout.Branch, _ = tryGit(w.Repo, "branch", "--show-current") },
		func() {
			if main := DefaultBranch(w.Repo); main != "" && main != w.Base {
				review.DefaultBranch = main
			}
		},
		func() {
			status, _ := tryGit(w.Repo, "status", "--porcelain", "--untracked-files=no")
			review.Checkout.Dirty = status != ""
		},
		func() {
			if upstream := w.upstream(); upstream != "" {
				review.Unpushed = &struct {
					Upstream string `json:"upstream"`
					Count    int    `json:"count"`
				}{upstream, count(w.Repo, "rev-list", "--count", upstream+".."+w.Base)}
			}
		},
		func() { part, err = w.branchPartOf(commitHash) },
	)
	if err != nil {
		return nil, err
	}
	if part.Gone {
		review.Unpushed = nil
		return review, nil
	}
	review.BranchExists, review.Merged, review.Head, review.Behind = part.BranchExists, part.Merged, part.Head, part.Behind
	review.Conflicts, review.Commits, review.Files, review.Commit = part.Conflicts, part.Commits, part.Files, part.Commit
	review.Diff, review.DiffTruncated, review.Omitted = part.Diff, part.DiffTruncated, part.Omitted
	return review, nil
}

// branchPartOf is the kept part while the commits it was read from stand, else read now.
func (w *Worktree) branchPartOf(commitHash string) (*branchPart, error) {
	branch, base, remote := w.tips()
	key := strings.Join([]string{w.Base, w.BaseCommit, commitHash, tipOf(branch), tipOf(base), tipOf(remote), w.PRHead}, "\x00")
	if branch == nil {
		if w.Merged == nil {
			return &branchPart{Gone: true}, nil
		}
		key += "\x00" + w.Merged.From + "\x00" + w.Merged.To + "\x00" + strings.Repeat("+", len(w.Merged.Commits))
	}
	slot := w.Repo + "\x00" + w.Branch + "\x00" + commitHash
	reviews.Lock()
	kept, ok := reviews.kept[slot]
	reviews.Unlock()
	if ok && kept.key == key {
		return kept.part, nil
	}
	var part *branchPart
	var err error
	if branch == nil {
		part, err = w.mergedPart(commitHash)
	} else {
		part, err = w.livePart(commitHash, branch, remote != nil)
	}
	if err != nil {
		return nil, err
	}
	reviews.Lock()
	if len(reviews.kept) >= reviewsKept {
		clear(reviews.kept)
	}
	reviews.kept[slot] = keptReview{key: key, part: part}
	reviews.Unlock()
	return part, nil
}

func tipOf(t *tip) string {
	if t == nil {
		return "-"
	}
	return t.full
}

// mergedPart is a branch gone after Sindri merged it: what the merge brought in.
func (w *Worktree) mergedPart(commitHash string) (*branchPart, error) {
	part := &branchPart{Merged: true, Conflicts: []string{}, Commits: []Commit{}}
	for _, c := range w.Merged.Commits {
		c.Merged = true
		part.Commits = append(part.Commits, c)
	}
	commit, err := findCommit(part.Commits, commitHash, w.Branch)
	if err != nil {
		return nil, err
	}
	part.Commit = commit
	spec := []string{w.Merged.From, w.Merged.To}
	if commit != nil {
		spec = []string{commit.Hash + "^", commit.Hash}
	}
	w.readDiff(part, spec)
	return part, nil
}

// livePart is a branch that still exists: its commits, which of them base
// has, how it merges, and its diff.
func (w *Worktree) livePart(commitHash string, branch *tip, hasRemote bool) (*branchPart, error) {
	part := &branchPart{BranchExists: true, Head: branch.short, Conflicts: []string{}, Commits: []Commit{}}
	var cutHere, inBase, inRemote bool
	var pending []Commit
	var since []Commit
	together(
		func() { cutHere = gitOK(w.Repo, "merge-base", "--is-ancestor", w.BaseCommit, w.Branch) },
		func() { pending = w.commitsIn(w.Base + ".." + w.Branch) },
		func() { since = w.commitsIn(w.BaseCommit + ".." + w.Branch) },
		func() { inBase = gitOK(w.Repo, "merge-base", "--is-ancestor", w.Branch, w.Base) },
		func() {
			inRemote = hasRemote && gitOK(w.Repo, "merge-base", "--is-ancestor", w.Branch, "refs/remotes/origin/"+w.Base)
		},
		func() { part.Conflicts = w.conflicts() },
		func() { part.Behind = count(w.Repo, "rev-list", "--count", w.Branch+".."+w.Base) },
	)
	from := w.Base
	if cutHere {
		from = w.BaseCommit
	} else {
		since = pending
	}
	isPending := map[string]bool{}
	for _, c := range pending {
		isPending[c.Hash] = true
	}
	// Squashed or rebased on GitHub: base has the work under other commits.
	byPullRequest := w.PRHead != "" && branch.full == w.PRHead
	for _, c := range since {
		c.Merged = byPullRequest || !isPending[c.Hash]
		part.Commits = append(part.Commits, c)
	}
	// A branch with no commits of its own is an ancestor of base too: that is nothing committed yet, not a merge.
	part.Merged = len(part.Commits) > 0 && (inBase || inRemote || byPullRequest)
	rangeSpec := w.Base + "..." + w.Branch
	if part.Merged {
		rangeSpec = from + "..." + w.Branch
		part.Conflicts, part.Behind = []string{}, 0
	}
	commit, err := findCommit(part.Commits, commitHash, w.Branch)
	if err != nil {
		return nil, err
	}
	part.Commit = commit
	spec := []string{rangeSpec}
	if commit != nil {
		spec = []string{commit.Hash + "^", commit.Hash}
	}
	w.readDiff(part, spec)
	return part, nil
}

// readDiff reads the files and the diff of spec, at the same time.
func (w *Worktree) readDiff(part *branchPart, spec []string) {
	var diff string
	together(
		func() { part.Files = w.numstat(spec...) },
		func() { diff, _ = git(w.Repo, append([]string{"-c", "core.quotepath=false", "diff"}, spec...)...) },
	)
	part.Diff, part.Omitted = fitDiff(diff, DiffMax)
	part.DiffTruncated = slices.ContainsFunc(part.Omitted, func(o Omitted) bool { return o.Why == "too long" })
}
