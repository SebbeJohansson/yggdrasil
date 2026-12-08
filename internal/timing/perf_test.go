package timing

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestSummarize(t *testing.T) {
	cost := 0.5
	tokens := 100
	var samples []Sample
	for ms := int64(1); ms <= 20; ms++ {
		samples = append(samples, Sample{Name: "inbox", MS: ms, OK: true})
	}
	samples = append(samples, Sample{Name: "inbox", MS: 5000, OK: false},
		Sample{Name: "agent turn", MS: 60000, OK: true, CostUSD: &cost, Tokens: &tokens, Detail: "b"},
		Sample{Name: "agent turn", MS: 30000, OK: true, CostUSD: &cost, Detail: "a"})
	stats := Summarize("step", samples)
	if len(stats) != 2 || stats[0].Name != "agent turn" || stats[1].Name != "inbox" {
		t.Fatalf("got %+v", stats)
	}
	inbox := stats[1]
	// The failure counts as an error, and stays out of the times.
	if inbox.Count != 21 || inbox.Errors != 1 || inbox.P50MS != 10 || inbox.P95MS != 19 {
		t.Fatalf("got %+v", inbox)
	}
	agent := stats[0]
	if *agent.CostUSD != 1 || *agent.Tokens != 100 || *agent.Detail != "a, b" || agent.P50MS != 30000 || agent.P95MS != 60000 {
		t.Fatalf("got %+v", agent)
	}
}

func TestSince(t *testing.T) {
	now := time.UnixMilli(10 * 24 * 3600 * 1000)
	for query, want := range map[string]int64{"": now.Add(-24 * time.Hour).UnixMilli(), "?since=7d": now.Add(-7 * 24 * time.Hour).UnixMilli(), "?since=1h": now.Add(-time.Hour).UnixMilli()} {
		got, err := Since(httptest.NewRequest("GET", "/v1/perf"+query, nil), now)
		if err != nil || got != want {
			t.Errorf("%q: got %d %v", query, got, err)
		}
	}
	for _, bad := range []string{"?since=31d", "?since=d", "?since=-1h", "?since=5m", "?since=x"} {
		if _, err := Since(httptest.NewRequest("GET", "/v1/perf"+bad, nil), now); err == nil {
			t.Errorf("%q passed", bad)
		}
	}
}
