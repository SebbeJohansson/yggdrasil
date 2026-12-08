package hlidskjalf

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yggdrasil/internal/alert"
)

func learner(t *testing.T) (*Hlidskjalf, string, *[]string) {
	t.Helper()
	dir, _ := fixture(t)
	store := open(t)
	if _, err := store.Ingest(dir); err != nil {
		t.Fatal(err)
	}
	h := New(store, dir, alert.NewClient("", ""))
	h.Roots = []string{"/home/me/projects"}
	var asked []string
	h.Complete = func(_ context.Context, system, prompt, _ string) (string, error) {
		asked = append(asked, prompt)
		return "Here you go:\n```json\n" + `{"learnings":[
			{"type":"fix","text":"go build failed until the import was fixed.","about":["go build","Build", "build"]},
			{"type":"mood","text":"Felt good.","about":[]},
			{"type":"gotcha","text":"Read is faster than Bash for files.","about":["Read","main.go"]}]}` + "\n```", nil
	}
	return h, dir, &asked
}

func TestLearnReadsAQuietSessionOnceAndKeepsWhatItLearned(t *testing.T) {
	h, _, asked := learner(t)
	done, err := h.Learn(context.Background(), 3)
	if err != nil || done != 1 || len(*asked) != 1 {
		t.Fatalf("%d %v %d", done, err, len(*asked))
	}
	digest := (*asked)[0]
	for _, want := range []string{"Folder: /home/me/projects/demo", "Title: Fix the build", "## Prompt 1\nfix the build", "Failed: Bash: Exit code 1", "Claude wrote:\nFixed."} {
		if !strings.Contains(digest, want) {
			t.Fatalf("no %q in the digest:\n%s", want, digest)
		}
	}
	if strings.Contains(digest, "look around") {
		t.Fatalf("a subagent's prompt is not the session's:\n%s", digest)
	}
	if done, _ := h.Learn(context.Background(), 3); done != 0 || len(*asked) != 1 {
		t.Fatal("a session is read once")
	}
	status, err := h.Store.LearnStatus()
	if err != nil || status.Done != 1 || status.Pending != 0 {
		t.Fatalf("%v %+v", err, status)
	}
	graph, err := h.Store.Graph("", h.Roots, h.Projects)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, n := range graph.Nodes {
		kinds[n.Kind]++
	}
	if kinds["learning"] != 2 || kinds["project"] != 1 || kinds["session"] != 1 {
		t.Fatalf("an unknown type is dropped: %+v", kinds)
	}
	if !hasEdge(graph, "learning:1", "entity:go build", "about") || !hasEdge(graph, "learning:1", "entity:build", "about") || hasNode(graph, "entity:Build") {
		t.Fatalf("names are one entity whatever their case: %+v", graph.Edges)
	}
	if !hasEdge(graph, "learning:2", "entity:main.go", "about") {
		t.Fatalf("a file nobody changed is an entity: %+v", graph.Edges)
	}
	if !hasEdge(graph, "session:"+session, "project:demo", "in") || graph.Projects[0] != (ProjectTotals{Name: "demo", Sessions: 1, Learnings: 2}) {
		t.Fatalf("%+v %+v", graph.Edges, graph.Projects)
	}
}

func TestLearnWaitsWhileThePlanIsLow(t *testing.T) {
	h, _, asked := learner(t)
	used, resets := 91.0, h.Store.now().Add(time.Hour).Unix()
	if _, err := h.Store.RecordPlan(StatusInput{RateLimits: &StatusLimits{FiveHour: &statusWindow{UsedPercent: &used, ResetsAt: &resets}}}); err != nil {
		t.Fatal(err)
	}
	if done, err := h.Learn(context.Background(), 3); done != 0 || err != nil || len(*asked) != 0 {
		t.Fatalf("learned at 91%%: %d %v", done, err)
	}
}

func TestLearnGivesUpOnUnusableAnswersButNotOnAFailedCall(t *testing.T) {
	h, _, _ := learner(t)
	h.Complete = func(context.Context, string, string, string) (string, error) { return "", errors.New("sindri is down") }
	if _, err := h.Learn(context.Background(), 3); err == nil {
		t.Fatal("a failed call is an error")
	}
	if status, _ := h.Store.LearnStatus(); status.Pending != 1 {
		t.Fatalf("a failed call counts no try: %+v", status)
	}
	h.Complete = func(context.Context, string, string, string) (string, error) {
		return "I could not find anything.", nil
	}
	for range LearnTries {
		if _, err := h.Learn(context.Background(), 3); err != nil {
			t.Fatal(err)
		}
	}
	if status, _ := h.Store.LearnStatus(); status.Failed != 1 || status.Pending != 0 {
		t.Fatalf("given up after %d tries: %+v", LearnTries, status)
	}
}

func TestParseLearningsTakesAnEmptyList(t *testing.T) {
	learnings, err := ParseLearnings(`{"learnings":[]}`)
	if err != nil || len(learnings) != 0 {
		t.Fatal(learnings, err)
	}
	if _, err := ParseLearnings(`{"other":1}`); !errors.Is(err, ErrUnusable) {
		t.Fatal(err)
	}
}

func TestGraphHoldsMemoriesTheirLinksAndWhoWroteThem(t *testing.T) {
	h, dir, _ := learner(t)
	memories := filepath.Join(dir, "-home-me-projects-demo", "memory")
	if err := os.MkdirAll(memories, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"build-order.md": "---\nname: build-order\ndescription: Build the server before the app\nmetadata:\n  type: project\n---\n\nSee [[tooling]] and [[nowhere]].\n",
		"tooling.md":     "---\nname: tooling\ndescription: Which tools to use\n---\nPlain.\n",
		"MEMORY.md":      "- [Build order](build-order.md)\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(memories, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The session wrote build-order.md.
	if _, err := h.Store.db.Exec(`INSERT INTO tools (id, session, name, input, started_at) VALUES ('w1', ?, 'Write', ?, 1)`,
		session, `{"file_path":"`+filepath.Join(memories, "build-order.md")+`","content":"x"}`); err != nil {
		t.Fatal(err)
	}
	graph, err := h.Store.Graph("demo", h.Roots, h.Projects)
	if err != nil {
		t.Fatal(err)
	}
	var memory Node
	for _, n := range graph.Nodes {
		if n.ID == "memory:demo/build-order" {
			memory = n
		}
	}
	if memory.Detail != "Build the server before the app" || memory.Session != session || hasNode(graph, "memory:demo/MEMORY") {
		t.Fatalf("memory %+v in %+v", memory, graph.Nodes)
	}
	if !hasEdge(graph, "memory:demo/build-order", "memory:demo/tooling", "links") || !hasEdge(graph, "memory:demo/build-order", "session:"+session, "written") {
		t.Fatalf("edges %+v", graph.Edges)
	}
	for _, e := range graph.Edges {
		if !hasNode(graph, e.From) || !hasNode(graph, e.To) {
			t.Fatalf("an edge to nothing: %+v", e)
		}
	}
	other, err := h.Store.Graph("elsewhere", h.Roots, h.Projects)
	if err != nil || len(other.Nodes) != 0 || len(other.Projects) != 1 {
		t.Fatalf("another project's graph is empty, its totals are all: %v %+v", err, other)
	}
}

func TestGraphShowsAFileTwoSessionsChanged(t *testing.T) {
	h, _, _ := learner(t)
	for i, s := range []string{session, "s-2"} {
		if _, err := h.Store.db.Exec(`INSERT OR IGNORE INTO sessions (id, project, cwd, last_at) VALUES (?, 'f', '/home/me/projects/demo', 1)`, s); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Store.db.Exec(`INSERT OR IGNORE INTO prompts (id, session, at, text) VALUES (?, ?, 1, 'x')`, "q"+s, s); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Store.db.Exec(`INSERT INTO tools (id, session, name, input, started_at) VALUES (?, ?, 'Edit', '{"file_path":"/home/me/projects/demo/main.go"}', 1)`, "e"+string(rune('0'+i)), s); err != nil {
			t.Fatal(err)
		}
	}
	// Another project's main.go, changed twice, is never the one meant.
	for _, s := range []string{"o-1", "o-2"} {
		for _, q := range []string{
			`INSERT INTO sessions (id, project, cwd, last_at) VALUES ('` + s + `', 'g', '/home/me/projects/other', 1)`,
			`INSERT INTO prompts (id, session, at, text) VALUES ('q` + s + `', '` + s + `', 1, 'x')`,
			`INSERT INTO tools (id, session, name, input, started_at) VALUES ('e` + s + `', '` + s + `', 'Edit', '{"file_path":"/home/me/projects/other/main.go"}', 1)`,
		} {
			if _, err := h.Store.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := h.Learn(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	graph, err := h.Store.Graph("", h.Roots, h.Projects)
	if err != nil {
		t.Fatal(err)
	}
	file := "file:/home/me/projects/demo/main.go"
	if !hasEdge(graph, "session:"+session, file, "edited") || !hasEdge(graph, "session:s-2", file, "edited") {
		t.Fatalf("edges %+v", graph.Edges)
	}
	for _, n := range graph.Nodes {
		if n.Kind == "learning" && strings.Contains(n.Label, "Read is faster") && n.Project == "demo" &&
			(!hasEdge(graph, n.ID, file, "about") || hasEdge(graph, n.ID, "file:/home/me/projects/other/main.go", "about")) {
			t.Fatalf("a learning in demo naming main.go points at demo's: %+v", graph.Edges)
		}
	}
}

func hasNode(g Graph, id string) bool {
	for _, n := range g.Nodes {
		if n.ID == id {
			return true
		}
	}
	return false
}

func hasEdge(g Graph, from, to, kind string) bool {
	for _, e := range g.Edges {
		if e.From == from && e.To == to && e.Kind == kind {
			return true
		}
	}
	return false
}
