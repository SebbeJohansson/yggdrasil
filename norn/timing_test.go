package norn

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"yggdrasil/api"
	"yggdrasil/internal/contract"
	"yggdrasil/internal/contract/contracttest"
	"yggdrasil/internal/llm"
	"yggdrasil/internal/part"
	"yggdrasil/internal/timing"
)

func spec(t *testing.T) *contract.Spec {
	t.Helper()
	s, err := contract.Load(Name, api.Spec(Name))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// meetsSpec fails when body is not in the shape the spec gives the route's 200.
func meetsSpec(t *testing.T, method, path string, body any) {
	t.Helper()
	s := spec(t)
	schema, _, ok := s.Response(method, path, 200)
	if !ok {
		t.Fatalf("no 200 for %s %s in the spec", method, path)
	}
	if err := s.Validate(schema, body); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
}

func TestAMessageLeavesATimelineAcrossTheParts(t *testing.T) {
	n, p := newNorn(t)
	fake := withSindri(t, n)
	n.LLM.Record = func(call llm.Call) { _ = n.Store.AddCall(t.Context(), call) }
	status, body := call(t, p, "POST", "/v1/ask", map[string]string{"question": "/agent my-widget fix the DM titles", "session": "s9"})
	if status != 200 {
		t.Fatalf("ask: %d %v", status, body)
	}
	id, _ := body.(map[string]any)["timing"].(string)
	if session, _, ok := timing.Split(id); !ok || session != "s9" {
		t.Fatalf("no timing in %v", body)
	}
	if !slices.Contains(fake.timed, "/v1/work/code "+id) {
		t.Fatalf("the hand-over did not carry the timing: %v", fake.timed)
	}

	status, body = call(t, p, "GET", "/v1/timings/"+id, nil)
	if status != 200 {
		t.Fatalf("timing: %d %v", status, body)
	}
	meetsSpec(t, "GET", "/v1/timings/{id}", body)
	timeline := body.(map[string]any)
	if timeline["via"] != "/agent" || timeline["message"] != "fix the DM titles" {
		t.Fatalf("got %v", timeline)
	}
	var names []string
	for _, step := range timeline["steps"].([]any) {
		s := step.(map[string]any)
		names = append(names, s["part"].(string)+" "+s["step"].(string))
	}
	for _, want := range []string{"norn message", "norn memory recall", "norn sindri: POST /v1/work/code", "sindri hand-over: code"} {
		if !slices.Contains(names, want) {
			t.Errorf("no %q in %v", want, names)
		}
	}

	// Your message in the chat carries it, for the widget to open the timeline from.
	_, chat := call(t, p, "GET", "/v1/chat?session=s9", nil)
	first := chat.(map[string]any)["messages"].([]any)[0].(map[string]any)
	if first["timing"] != id {
		t.Fatalf("the turn has no timing: %v", first)
	}

	if status, _ := call(t, p, "GET", "/v1/timings/s9.1", nil); status != 404 {
		t.Fatalf("an unknown message: %d", status)
	}
	if status, _ := call(t, p, "GET", "/v1/timings/nope", nil); status != 400 {
		t.Fatalf("a malformed id: %d", status)
	}
}

func TestAnAgentTurnKeepsTheTimingItWasPostedWith(t *testing.T) {
	n, _ := newNorn(t)
	p := part.New(Name, map[string]string{contracttest.Owner: part.Owner, contracttest.Sender: "sindri"}, nil)
	n.Mount(p)
	request := httptest.NewRequest("POST", "/v1/conversations/s3/agent-turns", strings.NewReader(`{"agent":"a1","label":"Fix","content":"Done."}`))
	request.Header.Set("Authorization", "Bearer "+contracttest.Sender)
	request.Header.Set(timing.Header, "s3.42")
	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, request)
	if recorder.Code != 201 {
		t.Fatalf("got %d", recorder.Code)
	}
	turns, _ := n.Store.Chat(t.Context(), "s3", 0, 10)
	if len(turns) != 1 || turns[0].Timing == nil || *turns[0].Timing != "s3.42" {
		t.Fatalf("got %+v", turns)
	}
}

func TestRouteOf(t *testing.T) {
	for path, want := range map[string]string{
		"/v1/agents":                   "/v1/agents",
		"/v1/agents/a1":                "/v1/agents/{id}",
		"/v1/agents/a1/permissions/r1": "/v1/agents/{id}/permissions/{id}",
		"/v1/work/ask":                 "/v1/work/ask",
		"/v1/sessions/recent?since=1":  "/v1/sessions/recent",
	} {
		if got := routeOf(path); got != want {
			t.Errorf("%s: got %s", path, got)
		}
	}
}

func TestPerfGroupsStepsAndModelCalls(t *testing.T) {
	n, p := newNorn(t)
	withSindri(t, n)
	ctx := t.Context()
	prompt, output := 1200, 30
	for _, ms := range []int64{100, 300, 200} {
		_ = n.Store.AddCall(ctx, llm.Call{At: time.Now().UnixMilli(), Purpose: "dispatch", Backend: "xestrata", Model: "qwen", TotalMS: ms, Usage: llm.Usage{PromptTokens: &prompt, OutputTokens: &output}})
	}
	_ = n.Store.AddCall(ctx, llm.Call{At: time.Now().UnixMilli(), Purpose: "dispatch", Backend: "ollama", Model: "qwen", TotalMS: 9000, Error: "timeout"})
	if status, _ := call(t, p, "POST", "/v1/ask", map[string]string{"question": "/agent my-widget fix it", "session": "s5"}); status != 200 {
		t.Fatalf("ask: %d", status)
	}
	status, body := call(t, p, "GET", "/v1/perf?since=7d", nil)
	if status != 200 {
		t.Fatalf("perf: %d %v", status, body)
	}
	meetsSpec(t, "GET", "/v1/perf", body)
	stats := map[string]map[string]any{}
	for _, raw := range body.(map[string]any)["stats"].([]any) {
		stat := raw.(map[string]any)
		stats[stat["kind"].(string)+" "+stat["name"].(string)] = stat
	}
	dispatch := stats["model dispatch"]
	if dispatch == nil || dispatch["count"] != 4.0 || dispatch["errors"] != 1.0 || dispatch["p50Ms"] != 200.0 || dispatch["tokens"] != 3690.0 || dispatch["detail"] != "ollama · qwen, xestrata · qwen" {
		t.Fatalf("got %v", dispatch)
	}
	if stats["step message"] == nil || stats["step sindri: POST /v1/work/code"] == nil {
		t.Fatalf("no steps: %v", stats)
	}
	if status, _ := call(t, p, "GET", "/v1/perf?since=1y", nil); status != 400 {
		t.Fatalf("a bad window: %d", status)
	}
}

func TestTheDebugViewShowsTheDecisionAndWhatHandledEachMessage(t *testing.T) {
	n, p := newNorn(t)
	ctx := timing.With(t.Context(), n.Store.Timings, "s7.1")
	model := &Decision{Action: "delegate"}
	id, _ := n.Store.LogDecision(ctx, "s7", "what is in the cycle?", "prompt", "model", model, map[string]any{"action": "answer"}, []string{"no tools needed"}, 412)
	via := "dispatcher: answer"
	_, _ = n.Store.AddTurn(ctx, "s7", "user", "what is in the cycle?", nil, &id, &via)
	_, _ = n.Store.AddTurn(ctx, "s7", "assistant", "Nothing yet.", nil, nil, nil)
	rule := "rule: overview"
	_, _ = n.Store.AddTurn(t.Context(), "s7", "user", "which agents are there?", nil, nil, &rule)
	_, _ = n.Store.AddTurn(t.Context(), "s7", "user", "an old message, before vias", nil, nil, nil)

	status, body := call(t, p, "GET", "/v1/chat/llm-calls?session=s7", nil)
	if status != 200 {
		t.Fatalf("got %d %v", status, body)
	}
	meetsSpec(t, "GET", "/v1/chat/llm-calls", body)
	turns := body.(map[string]any)["turns"].([]any)
	if len(turns) != 2 {
		t.Fatalf("want the two messages something is known about: %v", turns)
	}
	first := turns[0].(map[string]any)
	decision, _ := first["decision"].(map[string]any)
	if first["via"] != via || first["timing"] != "s7.1" || decision == nil || decision["source"] != "model" || decision["ms"] != 412.0 ||
		decision["live"].(map[string]any)["action"] != "answer" || decision["beforeGuards"].(map[string]any)["action"] != "delegate" {
		t.Fatalf("got %v", first)
	}
	if second := turns[1].(map[string]any); second["via"] != rule || second["decision"] != nil || len(second["calls"].([]any)) != 0 {
		t.Fatalf("got %v", second)
	}
}
