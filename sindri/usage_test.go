package sindri

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"yggdrasil/internal/call"
)

func TestUsageTotalsAndWindow(t *testing.T) {
	store, err := OpenStore(t.TempDir() + "/s.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	u := &Usage{Store: store, Budget: 1000, Window: time.Hour, CopilotBudget: 10}
	now := store.ms()
	u.Record(UsageEntry{At: now, Source: "agent", Agent: "a1", GoalID: 7, Model: "sonnet", TokensIn: 300, CacheRead: 200, TokensOut: 100, CostUSD: 0.5})
	u.Record(UsageEntry{At: now, Source: "complete", Caller: "norn", Feature: "judge", Session: "goal-7", Model: "haiku", TokensIn: 200, TokensOut: 50})
	u.Record(UsageEntry{At: now, Source: "complete", Engine: "copilot", Caller: "norn", Session: "s1", Model: "claude-sonnet-5.5", TokensIn: 1000, TokensOut: 10, Credits: 2.5})
	u.Record(UsageEntry{At: now - int64(48*time.Hour/time.Millisecond), Source: "complete", Caller: "norn", TokensIn: 5000})
	r, err := u.Report(UsageFilter{Since: now - 1000})
	if err != nil {
		t.Fatal(err)
	}
	if r.Total.Calls != 3 || r.Total.TokensIn != 1500 || r.Total.TokensOut != 160 || r.Total.CacheRead != 200 || r.Total.Credits != 2.5 {
		t.Fatalf("total %+v", r.Total)
	}
	if len(r.ByGoal) != 2 || len(r.ByCaller) != 3 || len(r.ByEngine) != 2 || len(r.ByAgent) != 1 {
		t.Fatalf("groups %+v %+v %+v %+v", r.ByGoal, r.ByCaller, r.ByEngine, r.ByAgent)
	}
	if r.Recent != nil {
		t.Fatalf("recent without a goal or session: %+v", r.Recent)
	}
	// Claude's window leaves Copilot out.
	if r.Window.Tokens != 650 || r.Window.Share != 0.65 {
		t.Fatalf("window %+v", r.Window)
	}
	if r.Copilot.Credits != 2.5 || r.Copilot.Tokens != 1010 || r.Copilot.Share != 0.25 {
		t.Fatalf("copilot %+v", r.Copilot)
	}

	// A goal: its agent's turn and its conversation's call ("goal-7" names it).
	g, err := u.Report(UsageFilter{GoalID: 7})
	if err != nil {
		t.Fatal(err)
	}
	if g.Total.Calls != 2 || len(g.Recent) != 2 || g.Recent[0].Model == "" {
		t.Fatalf("goal %+v", g)
	}
	s, err := u.Report(UsageFilter{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Total.Calls != 1 || s.ByEngine[0].Key != "copilot" {
		t.Fatalf("session %+v", s)
	}
}

func TestUsageDeviceRefsCountOnce(t *testing.T) {
	store, err := OpenStore(t.TempDir() + "/s.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	u := &Usage{Store: store}
	e := UsageEntry{Source: "device", Device: "phone", Ref: "r1", Engine: "claude", TokensIn: 10, TokensOut: 5}
	u.Record(e)
	u.Record(e)
	r, err := u.Report(UsageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Total.Calls != 1 || r.ByCaller[0].Key != "device:phone" {
		t.Fatalf("%+v", r)
	}
}

func TestClaudeTokens(t *testing.T) {
	e := claudeTokens([]byte(`{"result":"x","total_cost_usd":0.02,"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":100,"cache_creation_input_tokens":7},"modelUsage":{"claude-haiku-4-5":{}}}`))
	if e.Model != "claude-haiku-4-5" || e.TokensIn != 117 || e.CacheRead != 100 || e.CacheWrite != 7 || e.TokensOut != 5 || e.CostUSD != 0.02 || e.Engine != "claude" {
		t.Fatalf("%+v", e)
	}
}

func TestCopilotUsage(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "session-state", "s1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// As Copilot CLI 1.0 writes it, trimmed.
	events := `{"type":"session.start","data":{}}
{"type":"session.usage_record","timestamp":"2026-11-29T15:38:27.000Z","data":{"usage":{"model":"claude-sonnet-5.5","inputTokens":26788,"outputTokens":5,"cacheReadTokens":0,"cacheWriteTokens":26784,"reasoningTokens":0,"initiator":"user","copilotUsage":{"tokenDetails":[{"batchSize":1000000,"costPerBatch":200000000000,"tokenCount":4,"tokenType":"input"},{"batchSize":1000000,"costPerBatch":10000000000,"tokenCount":0,"tokenType":"cache_read"},{"batchSize":1000000,"costPerBatch":250000000000,"tokenCount":26784,"tokenType":"cache_write"},{"batchSize":1000000,"costPerBatch":1000000000000,"tokenCount":5,"tokenType":"output"}]}}}}
{"type":"session.usage_record","timestamp":"2026-11-29T15:39:00.000Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":20,"reasoningTokens":8,"initiator":"agent"}}}
`
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}
	calls := copilotUsage(home, "s1")
	if len(calls) != 2 {
		t.Fatalf("%+v", calls)
	}
	first := calls[0]
	if first.Engine != "copilot" || first.Model != "claude-sonnet-5.5" || first.TokensIn != 26788 || first.CacheWrite != 26784 || first.TokensOut != 5 || first.At == 0 {
		t.Fatalf("%+v", first)
	}
	// 4×0.2 + 26784×0.25 + 5×1 credits per thousand tokens: 6.7018.
	if math.Abs(first.Credits-6.7018) > 1e-6 {
		t.Fatalf("credits %v", first.Credits)
	}
	if calls[1].Feature != "on its own" || calls[1].Reasoning != 8 || calls[1].Credits != 0 {
		t.Fatalf("%+v", calls[1])
	}
	if copilotUsage(home, "missing") != nil {
		t.Fatal("a missing session is no calls")
	}
}

func TestGoalOfSession(t *testing.T) {
	for session, want := range map[string]int64{"goal-12": 12, "goal-x": 0, "abc": 0, "": 0, "goal--3": 0} {
		if got := goalOfSession(session); got != want {
			t.Errorf("%q: %d, want %d", session, got, want)
		}
	}
}

func TestTheLedgerTellsHlidskjalfWhoAskedForASession(t *testing.T) {
	got := make(chan map[string]any, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["path"] = r.URL.Path
		got <- body
		w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	u := &Usage{Store: store, Hlidskjalf: call.New("hlidskjalf", server.URL, "token", time.Second)}
	u.Record(UsageEntry{Source: "agent", Agent: "a1", GoalID: 7, TokensIn: 10, ClaudeSession: "s-agent"})
	first := <-got
	if first["path"] != "/v1/attribute" || first["session"] != "s-agent" || first["caller"] != "agent" || first["goalId"] != float64(7) {
		t.Fatal(first)
	}
	u.Record(UsageEntry{Source: "complete", Caller: "norn", Feature: "judge", TokensIn: 10, ClaudeSession: "s-norn"})
	if second := <-got; second["caller"] != "norn" || second["feature"] != "judge" {
		t.Fatal(second)
	}
	u.Record(UsageEntry{Source: "complete", Caller: "norn", TokensIn: 10})
	select {
	case extra := <-got:
		t.Fatalf("no session, nothing to tell: %v", extra)
	case <-time.After(100 * time.Millisecond):
	}
	if claudeSession([]byte(`{"type":"result","session_id":"abc"}`)) != "abc" {
		t.Fatal("session id")
	}
}

func TestUsageSplitsChecksFromDevelopment(t *testing.T) {
	store, err := OpenStore(t.TempDir() + "/s.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	u := &Usage{Store: store}
	now := store.ms()
	if _, err := store.db.Exec(`INSERT INTO check_agents (agent, goal_id) VALUES ('chk', 7)`); err != nil {
		t.Fatal(err)
	}
	u.Record(UsageEntry{At: now, Source: "agent", Agent: "dev", GoalID: 7, TokensIn: 300, TokensOut: 100})
	u.Record(UsageEntry{At: now, Source: "agent", Agent: "chk", TokensIn: 40, TokensOut: 10})
	r, err := u.Report(UsageFilter{GoalID: 7})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.ByPurpose) != 2 || r.ByPurpose[0].Key != "development" || r.ByPurpose[0].TokensIn != 300 || r.ByPurpose[1].Key != "checks" || r.ByPurpose[1].TokensIn != 40 {
		t.Fatalf("by purpose %+v", r.ByPurpose)
	}
	if len(r.Recent) != 2 || r.Recent[0].Purpose != "checks" || r.Recent[1].Purpose != "development" {
		t.Fatalf("recent %+v", r.Recent)
	}
	empty, _ := u.Report(UsageFilter{GoalID: 99})
	if len(empty.ByPurpose) != 2 {
		t.Fatalf("empty %+v", empty.ByPurpose)
	}
	if all, _ := u.Report(UsageFilter{}); all.ByPurpose != nil {
		t.Fatalf("not a goal %+v", all.ByPurpose)
	}
}
