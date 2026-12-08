package hlidskjalf

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yggdrasil/internal/alert"
	"yggdrasil/internal/contract/contracttest"
	"yggdrasil/internal/part"
)

// lines turns entries into a transcript's text.
func lines(t *testing.T, entries ...map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, e := range entries {
		data, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	return b.String()
}

func usage(in, out, read, write1h int) map[string]any {
	return map[string]any{"input_tokens": in, "output_tokens": out, "cache_read_input_tokens": read,
		"cache_creation_input_tokens": write1h, "cache_creation": map[string]any{"ephemeral_5m_input_tokens": 0, "ephemeral_1h_input_tokens": write1h},
		"output_tokens_details": map[string]any{"thinking_tokens": 3}, "server_tool_use": map[string]any{"web_search_requests": 1}}
}

const session = "s-1"

func prompt(id, at, text string) map[string]any {
	return map[string]any{"type": "user", "sessionId": session, "uuid": "u-" + id, "promptId": id, "timestamp": at,
		"cwd": "/home/me/projects/demo", "gitBranch": "main", "version": "2.1.300", "message": map[string]any{"role": "user", "content": text}}
}

func assistant(msg, at string, u map[string]any, content ...map[string]any) map[string]any {
	return map[string]any{"type": "assistant", "sessionId": session, "requestId": "req-" + msg, "timestamp": at,
		"message": map[string]any{"id": msg, "model": "claude-opus-5-5", "content": content, "usage": u}}
}

func result(promptID, toolID, at, text string, isError bool) map[string]any {
	return map[string]any{"type": "user", "sessionId": session, "promptId": promptID, "timestamp": at,
		"message": map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": toolID, "content": text, "is_error": isError}}}}
}

// fixture writes a session with one prompt, two API calls (the first repeated
// once per block), a Bash call that fails and a Read that works, and a
// subagent with one call.
func fixture(t *testing.T) (dir, mainFile string) {
	dir = t.TempDir()
	project := filepath.Join(dir, "-home-me-projects-demo")
	if err := os.MkdirAll(filepath.Join(project, session, "subagents"), 0o700); err != nil {
		t.Fatal(err)
	}
	mainFile = filepath.Join(project, session+".jsonl")
	text := lines(t,
		map[string]any{"type": "ai-title", "sessionId": session, "aiTitle": "Fix the build"},
		prompt("p1", "2026-11-29T10:00:00Z", "fix the build"),
		assistant("m1", "2026-11-29T10:00:02Z", usage(10, 5, 1000, 200), map[string]any{"type": "thinking", "thinking": "hm"}),
		assistant("m1", "2026-11-29T10:00:03Z", usage(10, 40, 1000, 200),
			map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": "go build"}},
			map[string]any{"type": "tool_use", "id": "t2", "name": "Read", "input": map[string]any{"file_path": "/x"}}),
		result("p1", "t1", "2026-11-29T10:00:05Z", "Exit code 1", true),
		result("p1", "t2", "2026-11-29T10:00:03.500Z", "package main", false),
		assistant("m2", "2026-11-29T10:00:08Z", usage(2, 100, 1200, 0), map[string]any{"type": "text", "text": "Fixed."}),
	)
	if err := os.WriteFile(mainFile, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := lines(t,
		map[string]any{"type": "user", "sessionId": session, "promptId": "p1", "timestamp": "2026-11-29T10:00:04Z", "isSidechain": true,
			"message": map[string]any{"role": "user", "content": "look around"}},
		assistant("m3", "2026-11-29T10:00:06Z", usage(1, 7, 50, 0)),
	)
	if err := os.WriteFile(filepath.Join(project, session, "subagents", "agent-abc.jsonl"), []byte(sub), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, mainFile
}

func open(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	store.now = func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) }
	return store
}

func TestIngestCountsEachCallOnceAndTimesTheTools(t *testing.T) {
	dir, _ := fixture(t)
	store := open(t)
	if _, err := store.Ingest(dir); err != nil {
		t.Fatal(err)
	}
	report, err := store.Usage(0, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	total := report.Total
	if total.Calls != 3 || total.Input != 13 || total.Output != 147 || total.CacheRead != 2250 || total.CacheWrite != 200 || total.Thinking != 9 {
		t.Fatalf("total %+v", total)
	}
	if len(report.ByCaller) != 1 || report.ByCaller[0].Key != "you" {
		t.Fatalf("callers %+v", report.ByCaller)
	}
	if len(report.ByProject) != 1 || report.ByProject[0].Key != "/home/me/projects/demo" {
		t.Fatalf("projects %+v", report.ByProject)
	}
	tools, err := store.Tools(0)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]ToolTotals{}
	for _, tool := range tools {
		byName[tool.Name] = tool
	}
	if b := byName["Bash"]; b.Calls != 1 || b.Errors != 1 || b.MaxMs != 2000 {
		t.Fatalf("Bash %+v", b)
	}
	if r := byName["Read"]; r.Errors != 0 || r.MaxMs != 500 || r.ResultBytes != int64(len("package main")) {
		t.Fatalf("Read %+v", r)
	}
	trace, found, err := store.Trace("p1")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if trace.Title != "Fix the build" || trace.Text != "fix the build" || trace.Calls != 3 || trace.Tools != 2 || trace.ToolErrors != 1 || trace.Subagents != 1 {
		t.Fatalf("trace %+v", trace)
	}
	if len(trace.Spans) != 5 || trace.Spans[0].ID != "m1" || trace.Spans[0].Parent != "p1" {
		t.Fatalf("spans %+v", trace.Spans)
	}
	var bash Span
	for _, sp := range trace.Spans {
		if sp.ID == "t1" {
			bash = sp
		}
	}
	if bash.Parent != "m1" || !bash.Error || bash.ErrorText != "Exit code 1" || !strings.Contains(bash.ToolInput, "go build") {
		t.Fatalf("bash span %+v", bash)
	}
	replies := map[string]string{}
	for _, sp := range trace.Spans {
		if sp.Kind == "call" {
			replies[sp.ID] = sp.Reply
		}
	}
	if replies["m2"] != "Fixed." || replies["m1"] != "" {
		t.Fatalf("a call's reply is its text, never its thinking: %+v", replies)
	}
	traces, err := store.Traces(0, 10, 200, "")
	if err != nil || len(traces) != 1 || traces[0].EndAt != time.Date(2026, 11, 29, 10, 0, 8, 0, time.UTC).UnixMilli() {
		t.Fatalf("%v %+v", err, traces)
	}
}

func TestIngestReadsOnlyWhatIsNewAndWaitsForAHalfWrittenLine(t *testing.T) {
	dir, mainFile := fixture(t)
	store := open(t)
	if _, err := store.Ingest(dir); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.Ingest(dir); n != 0 {
		t.Fatalf("read %d lines again", n)
	}
	next := lines(t, prompt("p2", "2026-11-29T11:00:00Z", "and the tests"),
		assistant("m4", "2026-11-29T11:00:02Z", usage(1, 1, 0, 0)))
	file, _ := os.OpenFile(mainFile, os.O_APPEND|os.O_WRONLY, 0o600)
	half := len(next) - 10
	file.WriteString(next[:half])
	if _, err := store.Ingest(dir); err != nil {
		t.Fatal(err)
	}
	if report, _ := store.Usage(0, time.UTC); report.Total.Calls != 3 {
		t.Fatalf("a half-written call was counted: %+v", report.Total)
	}
	file.WriteString(next[half:])
	file.Close()
	if _, err := store.Ingest(dir); err != nil {
		t.Fatal(err)
	}
	report, _ := store.Usage(0, time.UTC)
	if report.Total.Calls != 4 {
		t.Fatalf("%+v", report.Total)
	}
	if trace, _, _ := store.Trace("p2"); trace.Calls != 1 {
		t.Fatalf("the new call belongs to the new prompt: %+v", trace)
	}
}

func TestAnOlderDatabaseReadsTheTranscriptsAgainForTheReplies(t *testing.T) {
	dir, _ := fixture(t)
	path := filepath.Join(t.TempDir(), "hlidskjalf.db")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Ingest(dir); err != nil {
		t.Fatal(err)
	}
	// As a database from before replies: read to the end, no replies.
	if _, err := store.db.Exec(`DELETE FROM replies; PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Ingest(dir); err != nil {
		t.Fatal(err)
	}
	trace, _, err := store.Trace("p1")
	if err != nil {
		t.Fatal(err)
	}
	reply := ""
	for _, sp := range trace.Spans {
		reply += sp.Reply
	}
	if reply != "Fixed." || trace.Calls != 3 || trace.Tools != 2 || trace.ToolErrors != 1 {
		t.Fatalf("read again, counted once: %q %+v", reply, trace)
	}
	report, err := store.Usage(0, time.UTC)
	if err != nil || report.Total.Output != 147 {
		t.Fatalf("%v %+v", err, report.Total)
	}
	// Opened again at the same version: nothing is read twice.
	store.Close()
	if store, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if n, err := store.Ingest(dir); err != nil || n != 0 {
		t.Fatalf("read %d lines again: %v", n, err)
	}
}

func TestExportNestsEverythingAndScrubKeepsOnlyTheNumbers(t *testing.T) {
	dir, _ := fixture(t)
	store := open(t)
	if _, err := store.Ingest(dir); err != nil {
		t.Fatal(err)
	}
	sessions, next, err := store.Export("", 10)
	if err != nil || next != "" || len(sessions) != 1 {
		t.Fatalf("%v %q %+v", err, next, sessions)
	}
	e := sessions[0]
	if e.Title != "Fix the build" || e.Cwd != "/home/me/projects/demo" || e.Branch != "main" || e.Caller != "you" || len(e.Prompts) != 1 {
		t.Fatalf("session %+v", e)
	}
	p := e.Prompts[0]
	if p.ID != "p1" || p.Text != "fix the build" || len(p.Calls) != 3 {
		t.Fatalf("prompt %+v", p)
	}
	byID := map[string]ExportCall{}
	for _, c := range p.Calls {
		byID[c.ID] = c
	}
	if m1 := byID["m1"]; len(m1.Tools) != 2 || m1.Output != 40 || m1.Tools[0].Name != "Bash" || !m1.Tools[0].Error || *m1.Tools[1].DurationMs != 500 {
		t.Fatalf("m1 %+v", m1)
	}
	if byID["m2"].Reply != "Fixed." || byID["m3"].Agent != "abc" {
		t.Fatalf("m2 %+v m3 %+v", byID["m2"], byID["m3"])
	}

	e.Project = ProjectOf(e.Cwd, e.Folder, []string{"/home/me/projects"})
	if e.Project != "demo" {
		t.Fatalf("project %q", e.Project)
	}
	e.Prompts[0].Calls[0].Tools[0].Name = "mcp__acme_crm__find_customer"
	aliases := &Aliases{}
	Scrub(&e, aliases)
	data, _ := json.Marshal(e)
	for _, secret := range []string{"demo", "/home/me", "main", "Fix the build", "fix the build", "Fixed.", "go build", "Exit code 1", "acme", "find_customer"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("%q left in %s", secret, data)
		}
	}
	for _, kept := range []string{`"project":"project-1"`, `"scrubbed":true`, `"name":"mcp__server-1__tool-1"`, `"name":"Read"`, `"output":100`, `"model":"claude-opus-5-5"`} {
		if !strings.Contains(string(data), kept) {
			t.Fatalf("no %s in %s", kept, data)
		}
	}
	if aliases.For("project", "demo") != "project-1" || aliases.For("project", "other") != "project-2" {
		t.Fatal("an alias is the same for the same name")
	}
}

func TestProjectOfGroupsWorktreesWithTheirRepo(t *testing.T) {
	roots := []string{"/home/me/projects"}
	for cwd, want := range map[string]string{
		"/home/me/projects/yggdrasil":                                "yggdrasil",
		"/home/me/projects/yggdrasil/workspace":                      "yggdrasil",
		"/home/me/projects/.agent-worktrees/my-widget/fix-goals-9f0": "my-widget",
		"/tmp/scratch": "scratch",
		"":             "-home-me-folder",
	} {
		if got := ProjectOf(cwd, "-home-me-folder", roots); got != want {
			t.Errorf("%q: got %q, want %q", cwd, got, want)
		}
	}
}

func TestAttributionsNameTheCallerAndTheGoal(t *testing.T) {
	dir, _ := fixture(t)
	store := open(t)
	store.Ingest(dir)
	if err := store.Attribute(Attribution{Session: session, Caller: "agent", Agent: "a1", GoalID: 7}); err != nil {
		t.Fatal(err)
	}
	report, _ := store.Usage(0, time.UTC)
	if report.ByCaller[0].Key != "agent" || report.ByGoal[0].Key != "7" {
		t.Fatalf("%+v %+v", report.ByCaller, report.ByGoal)
	}
	store.Attribute(Attribution{Session: session, Caller: "norn", Feature: "judge"})
	report, _ = store.Usage(0, time.UTC)
	if report.ByCaller[0].Key != "norn:judge" || report.ByGoal[0].Key != "7" {
		t.Fatalf("%+v %+v", report.ByCaller, report.ByGoal)
	}
}

func status(t *testing.T, fiveHour float64, resets int64) StatusInput {
	var in StatusInput
	body := `{"session_id":"s-1","model":{"id":"claude-opus-5-5"},"rate_limits":{"five_hour":{"used_percentage":` +
		jsonFloat(fiveHour) + `,"resets_at":` + jsonInt(resets) + `},"seven_day":{"used_percentage":41.2,"resets_at":` + jsonInt(resets+86400) + `}}}`
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		t.Fatal(err)
	}
	return in
}

func jsonFloat(f float64) string { data, _ := json.Marshal(f); return string(data) }
func jsonInt(i int64) string     { data, _ := json.Marshal(i); return string(data) }

func TestThePlanIsStoredWhenItChangesAndForgottenWhenItResets(t *testing.T) {
	store := open(t)
	now := store.now().Unix()
	if stored, _ := store.RecordPlan(StatusInput{}); stored {
		t.Fatal("no limits, nothing to store")
	}
	if stored, err := store.RecordPlan(status(t, 23.5, now+3600)); !stored || err != nil {
		t.Fatal(stored, err)
	}
	if stored, _ := store.RecordPlan(status(t, 23.5, now+3600)); stored {
		t.Fatal("the same shares were stored twice")
	}
	if stored, _ := store.RecordPlan(status(t, 30, now+3600)); !stored {
		t.Fatal("a change was not stored")
	}
	plan, _ := store.Plan()
	if !plan.Known || plan.FiveHour.UsedPercent != 30 || plan.SevenDay.UsedPercent != 41.2 {
		t.Fatalf("%+v", plan)
	}
	if name, top := plan.Highest(); name != "7-day" || top.UsedPercent != 41.2 {
		t.Fatal(name, top)
	}
	store.now = func() time.Time { return time.Unix(now+7200, 0) }
	plan, _ = store.Plan()
	if plan.FiveHour != nil || plan.SevenDay == nil {
		t.Fatalf("the 5-hour window has reset: %+v", plan)
	}
}

// fakeGjallar records what it is sent.
type fakeGjallar struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeGjallar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, r.URL.Path)
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{}`))
}

func (f *fakeGjallar) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return ""
	}
	return f.calls[len(f.calls)-1]
}

func TestTheAlertFollowsTheMostUsedWindow(t *testing.T) {
	gjallar := &fakeGjallar{}
	server := httptest.NewServer(gjallar)
	defer server.Close()
	store := open(t)
	h := New(store, t.TempDir(), alert.NewClient(server.URL, "token"))
	now := store.now().Unix()
	store.RecordPlan(status(t, 50, now+3600))
	h.CheckPlan(context.Background())
	if gjallar.last() != "/v1/alerts/resolve" {
		t.Fatalf("after a restart, a left-over alert is resolved: %v", gjallar.calls)
	}
	store.RecordPlan(status(t, 85, now+3600))
	h.CheckPlan(context.Background())
	if gjallar.last() != "/v1/alerts" {
		t.Fatalf("85%% raises: %v", gjallar.calls)
	}
	store.RecordPlan(status(t, 10, now+3600))
	h.CheckPlan(context.Background())
	if gjallar.last() != "/v1/alerts/resolve" {
		t.Fatalf("10%% resolves: %v", gjallar.calls)
	}
	count := len(gjallar.calls)
	h.CheckPlan(context.Background())
	if len(gjallar.calls) != count {
		t.Fatal("resolved once is enough")
	}
}

func send(t *testing.T, p *part.Part, token, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, path, reader)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, request)
	var answer map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &answer)
	return recorder.Code, answer
}

func TestMeetsItsContract(t *testing.T) {
	dir, _ := fixture(t)
	store := open(t)
	store.now = time.Now
	h := New(store, dir, alert.NewClient("", ""))
	p := part.New(Name, contracttest.Tokens(), nil)
	h.Mount(p, time.Minute)
	if code, answer := send(t, p, contracttest.Owner, "POST", "/v1/ingest", nil); code != http.StatusAccepted || answer["started"] != true {
		t.Fatal(code, answer)
	}
	h.Wait()
	if code, _ := send(t, p, contracttest.Owner, "GET", "/v1/traces/p1", nil); code != http.StatusOK {
		t.Fatal(code)
	}
	if code, _ := send(t, p, contracttest.Owner, "GET", "/v1/traces/nope", nil); code != http.StatusNotFound {
		t.Fatal(code)
	}
	if code, _ := send(t, p, contracttest.Sender, "GET", "/v1/export", nil); code != http.StatusForbidden {
		t.Fatalf("a part may not export: %d", code)
	}
	if code, answer := send(t, p, contracttest.Owner, "GET", "/v1/export?limit=1", nil); code != http.StatusOK || len(answer["sessions"].([]any)) != 1 || answer["next"] != "" {
		t.Fatal(code, answer)
	}
	if code, _ := send(t, p, contracttest.Owner, "GET", "/v1/usage?since=yesterday", nil); code != http.StatusBadRequest {
		t.Fatal(code)
	}
	if code, _ := send(t, p, contracttest.Sender, "POST", "/v1/attribute", map[string]any{}); code != http.StatusBadRequest {
		t.Fatal(code)
	}
	if code, _ := send(t, p, contracttest.Sender, "POST", "/v1/attribute", map[string]any{"session": session, "goalId": 3}); code != http.StatusOK {
		t.Fatal(code)
	}
	if code, answer := send(t, p, contracttest.Owner, "GET", "/v1/usage?since=2026-01-01", nil); code != http.StatusOK || answer["byCaller"].([]any)[0].(map[string]any)["key"] != "sender" {
		t.Fatal(code, answer)
	}
	if code, answer := send(t, p, contracttest.Owner, "POST", "/v1/plan", map[string]any{"rate_limits": map[string]any{"five_hour": map[string]any{"used_percentage": 12, "resets_at": time.Now().Unix() + 600}}}); code != http.StatusOK || answer["stored"] != true {
		t.Fatal(code, answer)
	}
	contracttest.Run(t, p)
}
