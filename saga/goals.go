package saga

// Goals on every device. A goal lives in the Sindri of the machine it runs
// on, so without this you could only see how it goes from a device that
// reaches that machine directly (the tailnet, nodes.json). Sága sends a short
// view of this machine's goals with its sessions in `sindri.sessions`, so the
// phone and every other machine can tell how a goal goes even when this one
// is out of reach. Looking is all: doing something to a goal stays with the
// machine's own Sindri.

import (
	"context"
	"net/http"
	"sort"
)

const (
	// goalsMax is how many goals go to Mímir: the open ones first, then the
	// most recently finished.
	goalsMax = 40
	// goalsFinishedFor is how long a merged or closed goal keeps going along,
	// so you can still see that it finished.
	goalsFinishedFor = 7 * 24 * 60 * 60 * 1000 // millis
	// goalTextMax is how much of a part's result goes along.
	goalTextMax = 300
)

// RemoteGoal is one goal as it goes to Mímir. Times are epoch millis.
type RemoteGoal struct {
	ID    int64    `json:"id"`
	At    int64    `json:"at"`
	Title string   `json:"title"`
	Repos []string `json:"repos"`
	// State is draft, running, needs-you, done, merged or closed.
	State string `json:"state"`
	// Next is the one thing to do next, in Sindri's words.
	Next     RemoteGoalNext `json:"next"`
	ClosedAt *int64         `json:"closedAt,omitempty"`
	Night    bool           `json:"night,omitempty"`
	// LastActivity is the latest of its parts' activity, or when it was made.
	LastActivity int64            `json:"lastActivity"`
	Parts        []RemoteGoalPart `json:"parts"`
	Check        *RemoteGoalCheck `json:"check,omitempty"`
	Ship         *RemoteGoalShip  `json:"ship,omitempty"`
}

// RemoteGoalNext is a goal's next step.
type RemoteGoalNext struct {
	Action string `json:"action"`
	Text   string `json:"text,omitempty"`
	Repo   string `json:"repo,omitempty"`
}

// RemoteGoalPart is one of a goal's agents, one per repo (and its planner).
type RemoteGoalPart struct {
	Repo         string `json:"repo,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Status       string `json:"status"`
	Branch       string `json:"branch,omitempty"`
	Merged       bool   `json:"merged,omitempty"`
	LastActivity int64  `json:"lastActivity"`
	Result       string `json:"result,omitempty"`
}

// RemoteGoalCheck is the goal's last fresh check.
type RemoteGoalCheck struct {
	State   string `json:"state"`
	Round   int    `json:"round,omitempty"`
	Pass    *bool  `json:"pass,omitempty"`
	EndedAt int64  `json:"endedAt,omitempty"`
	Note    string `json:"note,omitempty"`
}

// RemoteGoalShip is the goal's pull requests being shipped.
type RemoteGoalShip struct {
	State string               `json:"state"`
	Note  string               `json:"note,omitempty"`
	Parts []RemoteGoalShipPart `json:"parts"`
}

// RemoteGoalShipPart is one repo's pull request.
type RemoteGoalShipPart struct {
	Repo   string `json:"repo"`
	URL    string `json:"url,omitempty"`
	CI     string `json:"ci,omitempty"`
	Review string `json:"review,omitempty"`
	Merged bool   `json:"merged,omitempty"`
}

// sindriGoals is what Sága reads of Sindri's GET /v1/goals.
type sindriGoals struct {
	Goals []struct {
		ID       int64    `json:"id"`
		At       int64    `json:"at"`
		Title    string   `json:"title"`
		Repos    []string `json:"repos"`
		ClosedAt *int64   `json:"closedAt"`
		Night    bool     `json:"night"`
		State    string   `json:"state"`
		Next     struct {
			Action string `json:"action"`
			Text   string `json:"text"`
			Repo   string `json:"repo"`
		} `json:"next"`
		Tasks []struct {
			Repo         *string `json:"repo"`
			Kind         string  `json:"kind"`
			Status       string  `json:"status"`
			Branch       *string `json:"branch"`
			Merged       bool    `json:"merged"`
			LastActivity int64   `json:"lastActivity"`
			Result       *string `json:"result"`
			MergedAt     int64   `json:"mergedAt"`
		} `json:"tasks"`
		Check *struct {
			State   string `json:"state"`
			Round   int    `json:"round"`
			EndedAt int64  `json:"endedAt"`
			Note    string `json:"note"`
			Verdict *struct {
				Pass bool `json:"pass"`
			} `json:"verdict"`
		} `json:"check"`
		Ship *struct {
			State     string `json:"state"`
			Note      string `json:"note"`
			UpdatedAt int64  `json:"updatedAt"`
			Parts     []struct {
				Repo   string `json:"repo"`
				URL    string `json:"url"`
				CI     string `json:"ci"`
				Review string `json:"review"`
				Merged bool   `json:"merged"`
			} `json:"parts"`
		} `json:"ship"`
	} `json:"goals"`
}

// readGoals is this machine's goals as they go to Mímir: every open one and
// those finished in the last week, the open ones first, at most goalsMax.
func (s *Saga) readGoals(ctx context.Context) ([]RemoteGoal, error) {
	var view sindriGoals
	if err := s.Sindri.Do(ctx, http.MethodGet, "/v1/goals", nil, &view); err != nil {
		return nil, err
	}
	now := s.now().UnixMilli()
	out := []RemoteGoal{}
	for _, g := range view.Goals {
		goal := RemoteGoal{ID: g.ID, At: g.At, Title: clip(g.Title, 300), Repos: g.Repos, State: g.State, ClosedAt: g.ClosedAt, Night: g.Night,
			Next: RemoteGoalNext{Action: g.Next.Action, Text: g.Next.Text, Repo: g.Next.Repo}, LastActivity: g.At, Parts: []RemoteGoalPart{}}
		if goal.Repos == nil {
			goal.Repos = []string{}
		}
		finishedAt := int64(0)
		for _, t := range g.Tasks {
			p := RemoteGoalPart{Kind: t.Kind, Status: t.Status, Merged: t.Merged, LastActivity: t.LastActivity}
			if t.Repo != nil {
				p.Repo = *t.Repo
			}
			if t.Branch != nil {
				p.Branch = *t.Branch
			}
			if t.Result != nil {
				p.Result = clip(*t.Result, goalTextMax)
			}
			goal.LastActivity = max(goal.LastActivity, t.LastActivity, t.MergedAt)
			finishedAt = max(finishedAt, t.MergedAt)
			goal.Parts = append(goal.Parts, p)
		}
		if c := g.Check; c != nil {
			check := &RemoteGoalCheck{State: c.State, Round: c.Round, EndedAt: c.EndedAt, Note: clip(c.Note, goalTextMax)}
			if c.Verdict != nil {
				pass := c.Verdict.Pass
				check.Pass = &pass
			}
			goal.Check = check
			goal.LastActivity = max(goal.LastActivity, c.EndedAt)
		}
		if sh := g.Ship; sh != nil {
			ship := &RemoteGoalShip{State: sh.State, Note: clip(sh.Note, goalTextMax), Parts: []RemoteGoalShipPart{}}
			for _, p := range sh.Parts {
				ship.Parts = append(ship.Parts, RemoteGoalShipPart{Repo: p.Repo, URL: p.URL, CI: p.CI, Review: p.Review, Merged: p.Merged})
			}
			goal.Ship = ship
			goal.LastActivity = max(goal.LastActivity, sh.UpdatedAt)
		}
		if g.ClosedAt != nil {
			finishedAt = *g.ClosedAt
		}
		if finished(goal) {
			if finishedAt == 0 {
				finishedAt = goal.LastActivity
			}
			if now-finishedAt > goalsFinishedFor {
				continue
			}
		}
		out = append(out, goal)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if fi, fj := finished(out[i]), finished(out[j]); fi != fj {
			return !fi
		}
		return out[i].LastActivity > out[j].LastActivity
	})
	if len(out) > goalsMax {
		out = out[:goalsMax]
	}
	return out, nil
}

// finished says whether a goal is over: merged or closed.
func finished(g RemoteGoal) bool { return g.State == "merged" || g.State == "closed" }
