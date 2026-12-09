package sindri

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"net/http/httptest"
	"yggdrasil/internal/contract/contracttest"
	"yggdrasil/internal/part"
)

const traceFixture = `{"type":"user","timestamp":"2026-12-09T10:00:00Z","message":{"content":"fix the build"}}
{"type":"assistant","timestamp":"2026-12-09T10:00:02Z","message":{"usage":{"output_tokens":42},"content":[{"type":"thinking","thinking":"look first"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go build ./..."}}]}}
{"type":"user","timestamp":"2026-12-09T10:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"boom"}]}}
{"type":"assistant","timestamp":"2026-12-09T10:00:06Z","message":{"content":[{"type":"text","text":"It failed."},{"type":"tool_use","id":"t2","name":"Read","input":{"file_path":"/a"}}]}}
`

func TestParseTracePairsToolsWithResults(t *testing.T) {
	steps := ParseTrace(traceFixture, false)
	if len(steps) != 5 {
		t.Fatalf("got %d steps: %+v", len(steps), steps)
	}
	if steps[0].Kind != "prompt" || steps[1].Kind != "thinking" || steps[1].Tokens != 42 {
		t.Fatalf("bad start: %+v", steps[:2])
	}
	tool := steps[2]
	if tool.Tool != "Bash" || tool.Summary != "go build ./..." || !tool.Error || tool.Pending || tool.DurationMs != 3000 {
		t.Fatalf("bad tool: %+v", tool)
	}
	if !steps[4].Pending {
		t.Fatalf("a call with no result is pending: %+v", steps[4])
	}
	if got := ParseTrace("cut off\n"+traceFixture, true); len(got) != 5 {
		t.Fatalf("a tail drops its first line: %d", len(got))
	}
}

func TestTraceRoute(t *testing.T) {
	claude := t.TempDir()
	folder := filepath.Join(claude, "projects", EncodeProjectDir("/home/me/site"))
	_ = os.MkdirAll(folder, 0o755)
	_ = os.WriteFile(filepath.Join(folder, "s1.jsonl"), []byte(traceFixture), 0o600)
	p := part.New(Name, contracttest.Tokens(), nil)
	s := &Sindri{Sessions: NewAgentSessions(ClaudeRoot{ClaudeDir: claude}, nil, nil)}
	s.mountTrace(p)
	server := httptest.NewServer(p)
	defer server.Close()
	get := func(token string) (*http.Response, Trace) {
		req, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/sessions/claude/s1/trace?dir=/home/me/site", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var body Trace
		_ = json.NewDecoder(res.Body).Decode(&body)
		return res, body
	}
	if res, body := get(contracttest.Owner); res.StatusCode != 200 || len(body.Steps) != 5 || body.Size == 0 {
		t.Fatalf("got %d %+v", res.StatusCode, body)
	}
	if res, _ := get(contracttest.Sender); res.StatusCode != http.StatusForbidden {
		t.Fatalf("a non-owner got %d", res.StatusCode)
	}
}
