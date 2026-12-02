package sindri

// What an agent's summary says from git (where its branch now merges, and
// whether it landed; where its other branches are), kept a few seconds.
// Asking git for it per agent took over a second for a few hundred agents,
// under the manager's lock, on every listing; a listing now reads it from
// here, filled outside the lock. A stale fact is used while it is read again
// in the background; one Sindri changed itself (a merge, a move) is dropped.

import (
	"sync"
	"time"
)

// factsFresh is how long a fact is used before it is read again.
const factsFresh = 5 * time.Second

// factsMax is how old a fact may be before a summary reads it again itself,
// for an agent no listing warms.
const factsMax = time.Minute

// factsAtOnce is how many agents' facts are read at the same time.
const factsAtOnce = 8

type landing struct {
	at     time.Time
	base   string
	landed bool
}

type placing struct {
	at     time.Time
	path   string
	merged bool
	ok     bool
}

var facts = struct {
	sync.Mutex
	land       map[string]landing
	place      map[string]placing
	refreshing map[string]bool
	// gen counts forgetFacts, so a read begun before one is not kept.
	gen int
}{land: map[string]landing{}, place: map[string]placing{}, refreshing: map[string]bool{}}

func landKey(w Worktree) string {
	return w.Repo + "\x00" + w.Branch + "\x00" + w.Base + "\x00" + w.BaseCommit
}

func placeKey(repo, branch string) string { return repo + "\x00" + branch }

// readLanding is where the branch merges now and whether it landed, from git.
func readLanding(w Worktree) landing {
	w.Retarget()
	return landing{at: time.Now(), base: w.Base, landed: w.IsLanded()}
}

func readPlacing(repo, branch string) placing {
	path, merged, ok := BranchPlace(repo, branch)
	return placing{at: time.Now(), path: path, merged: merged, ok: ok}
}

// landingOf is the worktree's landing, from the cache when it is there (even
// stale: warmFacts reads it again), else read now.
func landingOf(w Worktree) landing {
	key := landKey(w)
	facts.Lock()
	fact, ok := facts.land[key]
	gen := facts.gen
	facts.Unlock()
	if ok && time.Since(fact.at) < factsMax {
		return fact
	}
	fact = readLanding(w)
	facts.Lock()
	if gen == facts.gen {
		facts.land[key] = fact
	}
	facts.Unlock()
	return fact
}

func placingOf(repo, branch string) placing {
	key := placeKey(repo, branch)
	facts.Lock()
	fact, ok := facts.place[key]
	gen := facts.gen
	facts.Unlock()
	if ok && time.Since(fact.at) < factsMax {
		return fact
	}
	fact = readPlacing(repo, branch)
	facts.Lock()
	if gen == facts.gen {
		facts.place[key] = fact
	}
	facts.Unlock()
	return fact
}

// factsWanted is what warmFacts reads for some agents: copies, taken under
// the manager's lock, so reading git needs no lock.
type factsWanted struct {
	worktrees []Worktree
	branches  [][2]string
}

// wantedLocked is what the agents' summaries read from git. Call it with the manager's lock held.
func wantedLocked(agents ...*Agent) factsWanted {
	var want factsWanted
	for _, a := range agents {
		if a.Worktree != nil {
			want.worktrees = append(want.worktrees, *a.Worktree)
		}
		for _, b := range a.Branches {
			want.branches = append(want.branches, [2]string{b.Repo, b.Branch})
		}
	}
	return want
}

// warmFacts reads the facts missing from the cache, waiting for them, and
// the stale ones in the background. Call it without the manager's lock.
func warmFacts(want factsWanted) {
	var missing, stale []func()
	now := time.Now()
	facts.Lock()
	gen := facts.gen
	for _, w := range want.worktrees {
		key := landKey(w)
		fact, ok := facts.land[key]
		read := func() {
			fact := readLanding(w)
			facts.Lock()
			if gen == facts.gen {
				facts.land[key] = fact
			}
			delete(facts.refreshing, "l"+key)
			facts.Unlock()
		}
		switch {
		case !ok:
			missing = append(missing, read)
		case now.Sub(fact.at) > factsFresh && !facts.refreshing["l"+key]:
			facts.refreshing["l"+key] = true
			stale = append(stale, read)
		}
	}
	for _, b := range want.branches {
		repo, branch := b[0], b[1]
		key := placeKey(repo, branch)
		fact, ok := facts.place[key]
		read := func() {
			fact := readPlacing(repo, branch)
			facts.Lock()
			if gen == facts.gen {
				facts.place[key] = fact
			}
			delete(facts.refreshing, "p"+key)
			facts.Unlock()
		}
		switch {
		case !ok:
			missing = append(missing, read)
		case now.Sub(fact.at) > factsFresh && !facts.refreshing["p"+key]:
			facts.refreshing["p"+key] = true
			stale = append(stale, read)
		}
	}
	facts.Unlock()
	if len(stale) > 0 {
		go runAll(stale)
	}
	runAll(missing)
}

// runAll runs steps, factsAtOnce at a time.
func runAll(steps []func()) {
	var group sync.WaitGroup
	slots := make(chan struct{}, factsAtOnce)
	for _, step := range steps {
		group.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; group.Done() }()
			step()
		}()
	}
	group.Wait()
}

// forgetFacts drops every fact, after Sindri changed a branch itself.
func forgetFacts() {
	facts.Lock()
	clear(facts.land)
	clear(facts.place)
	facts.gen++
	facts.Unlock()
}
