package sindri

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	"yggdrasil/api"
	"yggdrasil/internal/contract"
	"yggdrasil/internal/contract/contracttest"
	"yggdrasil/internal/part"
	"yggdrasil/internal/timing"
)

func serve(t *testing.T, p *part.Part, method, path string, body any, headers map[string]string) (int, any) {
	t.Helper()
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	request := httptest.NewRequest(method, path, bytes.NewReader(payload))
	request.Header.Set("Authorization", "Bearer "+contracttest.Owner)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, request)
	var decoded any
	_ = json.Unmarshal(recorder.Body.Bytes(), &decoded)
	return recorder.Code, decoded
}

func TestAHandOverIsTimedUntilTheAgentSettles(t *testing.T) {
	w, norn := newWork(t)
	p := part.New(Name, contracttest.Tokens(), nil)
	w.MountWork(p)
	id := "s1.1700000000000"
	status, body := serve(t, p, "POST", "/v1/work/code", map[string]any{"session": "s1", "prompt": "change the work file", "name": "Change work", "projects": []string{"demo"}},
		map[string]string{timing.Header: id})
	if status != 200 {
		t.Fatalf("code: %d %v", status, body)
	}
	agent := body.(map[string]any)["parts"].([]any)[0].(map[string]any)["agentId"].(string)
	feedUntil(t, w, func() bool {
		tied, _ := w.Store.AgentTimingOf(agent)
		return tied == nil && len(norn.said()) > 0
	})
	if !slices.Contains(norn.timed(), id) {
		t.Fatalf("the agent's message went back without the timing: %v", norn.timed())
	}

	status, body = serve(t, p, "GET", "/v1/timings/"+id, nil, nil)
	if status != 200 {
		t.Fatalf("timing: %d %v", status, body)
	}
	spec, err := contract.Load(Name, api.Spec(Name))
	if err != nil {
		t.Fatal(err)
	}
	schema, _, _ := spec.Response("GET", "/v1/timings/{id}", 200)
	if err := spec.Validate(schema, body); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, step := range body.(map[string]any)["steps"].([]any) {
		s := step.(map[string]any)
		names = append(names, s["step"].(string))
		if s["step"] == "agent turn" && (s["ok"] != true || s["detail"] == nil) {
			t.Fatalf("the agent's turn: %v", s)
		}
		// The turn names its Claude Code session, so its cost is read from Hliðskjálf.
		if s["step"] == "agent turn" && s["claudeSession"] != agent {
			t.Fatalf("the agent's turn names session %v, want %s", s["claudeSession"], agent)
		}
	}
	for _, want := range []string{"hand-over: code", "agent turn", "post to norn"} {
		if !slices.Contains(names, want) {
			t.Errorf("no %q in %v", want, names)
		}
	}
}
