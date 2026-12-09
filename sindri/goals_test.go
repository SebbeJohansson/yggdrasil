package sindri

import "testing"

func TestGoalState(t *testing.T) {
	tasks := func(statuses ...string) []GoalTask {
		out := []GoalTask{}
		for i, s := range statuses {
			out = append(out, GoalTask{ID: int64(i), Status: s})
		}
		return out
	}
	for _, c := range []struct {
		name  string
		tasks []GoalTask
		want  string
	}{
		{"no tasks", nil, "draft"},
		{"one asks", tasks("running", "needs-you"), "needs-you"},
		{"one failed", tasks("done", "failed"), "needs-you"},
		{"one stopped", tasks("stopped"), "needs-you"},
		{"waiting to resume is not on you", tasks("scheduled", "done"), "running"},
		{"asks beats waiting to resume", tasks("scheduled", "needs-you"), "needs-you"},
		{"one runs", tasks("running", "done"), "running"},
		{"all done", tasks("done", "done"), "done"},
	} {
		if got := GoalState(c.tasks); got != c.want {
			t.Errorf("%s: GoalState = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestNextNamesRunningParts(t *testing.T) {
	repo := func(s string) *string { return &s }
	main := "main"
	tasks := []GoalTask{
		{ID: 1, Repo: repo("desktop"), Status: "done", Branch: &main, Merged: true},
		{ID: 2, Repo: repo("mobile"), Status: "running", Branch: &main, Merged: true},
	}
	if got := NextFor(tasks).Text; got != "Agents are working on mobile" {
		t.Errorf("next = %q", got)
	}
	if got := NextFor([]GoalTask{{ID: 1, Status: "running"}}).Text; got != "Agents are working" {
		t.Errorf("next without a repo = %q", got)
	}
}

func TestNextSaysScreenshotsHoldReview(t *testing.T) {
	repo := func(s string) *string { return &s }
	branch := "agent/x"
	shooting := GoalTask{ID: 1, Repo: repo("web"), Status: "running", Activity: "screenshots", Branch: &branch}
	if got := NextFor([]GoalTask{shooting}).Text; got != "Taking screenshots of the web changes before review" {
		t.Errorf("next = %q", got)
	}
	working := GoalTask{ID: 2, Repo: repo("api"), Status: "running", Branch: &branch}
	if got := NextFor([]GoalTask{shooting, working}).Text; got != "Agents are working on api; taking screenshots of the web changes before review" {
		t.Errorf("next mixed = %q", got)
	}
}
