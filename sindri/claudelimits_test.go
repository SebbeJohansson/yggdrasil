package sindri

import (
	"encoding/json"
	"testing"
)

func TestClaudeLimitsReadTheSessionAndTheWeek(t *testing.T) {
	var body claudeUsageBody
	raw := `{"five_hour":{"utilization":63.0,"resets_at":"2026-11-29T22:49:59.604925+00:00"},"seven_day":{"utilization":21.0,"resets_at":"2026-12-04T12:59:59.6+00:00"},"seven_day_opus":null}`
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	limits := body.limits()
	if len(limits) != 2 || limits[0].Kind != "session" || limits[0].Percent != 63 || limits[1].Kind != "weekly" || limits[1].Percent != 21 {
		t.Fatalf("limits = %+v", limits)
	}
	if limits[0].ResetsAt != 1795992599604 {
		t.Errorf("session resets at %d", limits[0].ResetsAt)
	}
}

func TestClaudeLimitsLeaveOutAWindowClaudeDidNotSend(t *testing.T) {
	var body claudeUsageBody
	_ = json.Unmarshal([]byte(`{"five_hour":{"utilization":10},"seven_day":null}`), &body)
	if limits := body.limits(); len(limits) != 1 || limits[0].ResetsAt != 0 {
		t.Fatalf("limits = %+v", limits)
	}
}
