package norn

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"yggdrasil/api"
	"yggdrasil/internal/contract"
	"yggdrasil/internal/contract/contracttest"
	"yggdrasil/internal/llm"
	"yggdrasil/internal/part"
	"yggdrasil/internal/trace"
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
	id, _ := body.(map[string]any)["trace"].(string)
	if session, _, ok := trace.Split(id); !ok || session != "s9" {
		t.Fatalf("no trace in %v", body)
	}
	if !slices.Contains(fake.traced, "/v1/work/code "+id) {
		t.Fatalf("the hand-over did not carry the trace: %v", fake.traced)
	}

	status, body = call(t, p, "GET", "/v1/traces/"+id, nil)
	if status != 200 {
		t.Fatalf("trace: %d %v", status, body)
	}
	meetsSpec(t, "GET", "/v1/traces/{id}", body)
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
	if first["trace"] != id {
		t.Fatalf("the turn has no trace: %v", first)
	}

	if status, _ := call(t, p, "GET", "/v1/traces/s9.1", nil); status != 404 {
		t.Fatalf("an unknown message: %d", status)
	}
	if status, _ := call(t, p, "GET", "/v1/traces/nope", nil); status != 400 {
		t.Fatalf("a malformed id: %d", status)
	}
}

func TestAnAgentTurnKeepsTheTraceItWasPostedWith(t *testing.T) {
	n, _ := newNorn(t)
	p := part.New(Name, map[string]string{contracttest.Owner: part.Owner, contracttest.Sender: "sindri"}, nil)
	n.Mount(p)
	request := httptest.NewRequest("POST", "/v1/conversations/s3/agent-turns", strings.NewReader(`{"agent":"a1","label":"Fix","content":"Done."}`))
	request.Header.Set("Authorization", "Bearer "+contracttest.Sender)
	request.Header.Set(trace.Header, "s3.42")
	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, request)
	if recorder.Code != 201 {
		t.Fatalf("got %d", recorder.Code)
	}
	turns, _ := n.Store.Chat(t.Context(), "s3", 0, 10)
	if len(turns) != 1 || turns[0].Trace == nil || *turns[0].Trace != "s3.42" {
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
