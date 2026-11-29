package sindri

// What a review says beside the diff: what was asked, what the agent says it
// did and left out, how the tests went on this commit, and whether the goal
// check holds the merge.

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// reportChars is the most of an agent's last message a review carries.
const reportChars = 4000

// ReviewTests is the test run Sindri made itself on the branch.
type ReviewTests struct {
	Status  string `json:"status"`
	Command string `json:"command"`
	Head    string `json:"head"`
	// Current is false when the branch has moved since the run.
	Current  bool `json:"current"`
	ExitCode *int `json:"exitCode,omitempty"`
}

// ReviewHold is why a merge would be refused by the goal check.
type ReviewHold struct {
	Reason string `json:"reason"`
	// CanForce is whether merging with `force` would get past it.
	CanForce bool `json:"canForce"`
}

// Omitted is a file whose diff body a review leaves out.
type Omitted struct {
	Path string `json:"path"`
	Why  string `json:"why"`
}

var notDoneLine = regexp.MustCompile(`(?i)^[\s*_>-]*not done:[\s*_]*(.*)$`)

// notDonePieces is the pieces an agent's message says it left out.
func notDonePieces(text string) []string {
	var pieces []string
	for _, line := range strings.Split(text, "\n") {
		if match := notDoneLine.FindStringSubmatch(line); match != nil {
			if piece := strings.TrimSpace(match[1]); piece != "" {
				pieces = append(pieces, piece)
			}
		}
	}
	return pieces
}

// describe adds what the agent knows about its branch to the review.
func (r *Review) describe(a *Agent) {
	r.Asked = TaskOf(a.Label)
	if !busy(a.Status) {
		said := cmp.Or(a.Result, a.LastText)
		r.NotDone = notDonePieces(said)
		if runes := []rune(said); len(runes) > reportChars {
			said = string(runes[:reportChars-1]) + "…"
		}
		r.Report = strings.TrimSpace(said)
	}
	if c := a.Check; c != nil && r.BranchExists {
		r.Tests = &ReviewTests{Status: c.Status, Command: c.Command, Head: c.Head, Current: c.Head == r.Head, ExitCode: c.ExitCode}
	}
}

// annotate adds what the agent's goal says about the branch: the goal's title
// as what was asked, and whether its check holds the merge.
func (w *Work) annotate(r *Review, agentID string) {
	if task, _ := w.Store.TaskOfAgent(agentID); task != nil && task.GoalID != nil {
		if goal, _ := w.Store.Goal(*task.GoalID); goal != nil {
			r.Asked = goal.Title
		}
	}
	if r.Merged || !r.BranchExists || !slices.ContainsFunc(r.Commits, func(c Commit) bool { return !c.Merged }) {
		return
	}
	if err := w.MergeGate(agentID, false); err != nil {
		r.Held = &ReviewHold{Reason: err.Error(), CanForce: w.MergeGate(agentID, true) == nil}
	}
}

// diffGenerated is the most of a generated file's diff worth reading.
const diffGenerated = 8_000

var generatedFile = regexp.MustCompile(`(^|/)(package-lock\.json|npm-shrinkwrap\.json|yarn\.lock|pnpm-lock\.yaml|bun\.lockb?|go\.sum|Cargo\.lock|composer\.lock|Gemfile\.lock|poetry\.lock|uv\.lock|gradle\.lockfile)$|\.(min\.(js|css)|map|snap)$`)

// fitDiff keeps whole files of a diff within limit, the smallest first, so one
// huge file does not push the others out; large generated files go anyway. A
// file left out keeps its `diff --git` line, and is named in omitted.
func fitDiff(diff string, limit int) (string, []Omitted) {
	var chunks []string
	for rest := diff; rest != ""; {
		end := strings.Index(rest[1:], "\ndiff --git ")
		if end < 0 {
			chunks = append(chunks, rest)
			break
		}
		chunks = append(chunks, rest[:end+2])
		rest = rest[end+2:]
	}
	paths, why := make([]string, len(chunks)), make([]string, len(chunks))
	order := make([]int, len(chunks))
	for i, chunk := range chunks {
		order[i] = i
		header, _, _ := strings.Cut(chunk, "\n")
		if at := strings.LastIndex(header, " b/"); at >= 0 {
			paths[i] = header[at+3:]
		}
		if len(chunk) > diffGenerated && generatedFile.MatchString(paths[i]) {
			why[i] = "generated"
		}
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(len(chunks[a]), len(chunks[b])) })
	used := 0
	for _, i := range order {
		if why[i] != "" {
			continue
		}
		if used+len(chunks[i]) > limit {
			why[i] = "too long"
			continue
		}
		used += len(chunks[i])
	}
	var out strings.Builder
	var omitted []Omitted
	for i, chunk := range chunks {
		if why[i] == "" {
			out.WriteString(chunk)
		} else {
			header, _, _ := strings.Cut(chunk, "\n")
			out.WriteString(header + "\n")
			omitted = append(omitted, Omitted{Path: paths[i], Why: why[i]})
		}
	}
	return out.String(), omitted
}
