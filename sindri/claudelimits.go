package sindri

// Claude's plan limits as Claude itself counts them: the session (5-hour) and
// weekly share used and when each resets. Read every 30 minutes from the
// endpoint Claude Code's /usage screen reads, with the sign-in the agents use
// (~/.claude/.credentials.json); it sends no prompt, so it costs no usage.
// The endpoint is not documented: when it fails or changes, the last answer
// is kept and GET /v1/usage simply leaves the limits out once it is stale.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ClaudeLimitsEvery is how often the limits are read.
const ClaudeLimitsEvery = 30 * time.Minute

// claudeLimitsStale is how old an answer may be before it is left out.
const claudeLimitsStale = 2 * time.Hour

const claudeLimitsURL = "https://api.anthropic.com/api/oauth/usage"

// ClaudeLimit is one of the plan's limits.
type ClaudeLimit struct {
	// Kind is "session" (the 5-hour window) or "weekly".
	Kind string `json:"kind"`
	// Percent is how much of it is used, 0–100.
	Percent float64 `json:"percent"`
	// ResetsAt is when it resets, in milliseconds; 0 when Claude did not say.
	ResetsAt int64 `json:"resetsAt,omitempty"`
}

// ClaudeLimits is the last answer.
type ClaudeLimits struct {
	// At is when it was read, in milliseconds.
	At     int64         `json:"at"`
	Limits []ClaudeLimit `json:"limits"`
}

// ClaudeLimitsReader reads and keeps Claude's limits.
type ClaudeLimitsReader struct {
	// Credentials is Claude Code's sign-in file.
	Credentials string
	Client      *http.Client
	Logf        func(string, ...any)
	mu          sync.Mutex
	last        *ClaudeLimits
}

// NewClaudeLimitsReader reads the sign-in under claudeDir.
func NewClaudeLimitsReader(claudeDir string, logf func(string, ...any)) *ClaudeLimitsReader {
	return &ClaudeLimitsReader{Credentials: filepath.Join(claudeDir, ".credentials.json"), Client: &http.Client{Timeout: 15 * time.Second}, Logf: logf}
}

// Run reads the limits now and every ClaudeLimitsEvery until ctx ends.
func (r *ClaudeLimitsReader) Run(ctx context.Context) {
	tick := time.NewTicker(ClaudeLimitsEvery)
	defer tick.Stop()
	for {
		if err := r.Refresh(ctx); err != nil && r.Logf != nil {
			r.Logf("claude limits: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Latest is the last answer, or nil when there is none or it is stale.
func (r *ClaudeLimitsReader) Latest() *ClaudeLimits {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.last == nil || time.Since(time.UnixMilli(r.last.At)) > claudeLimitsStale {
		return nil
	}
	copied := *r.last
	return &copied
}

// Refresh reads the limits once.
func (r *ClaudeLimitsReader) Refresh(ctx context.Context) error {
	token, err := r.token()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeLimitsURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	resp, err := r.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", claudeLimitsURL, resp.StatusCode)
	}
	var body claudeUsageBody
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return err
	}
	limits := body.limits()
	r.mu.Lock()
	r.last = &ClaudeLimits{At: time.Now().UnixMilli(), Limits: limits}
	r.mu.Unlock()
	return nil
}

func (r *ClaudeLimitsReader) token() (string, error) {
	raw, err := os.ReadFile(r.Credentials)
	if err != nil {
		return "", err
	}
	var creds struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(raw, &creds); err != nil {
		return "", err
	}
	if creds.OAuth.AccessToken == "" {
		return "", fmt.Errorf("no Claude sign-in in %s", r.Credentials)
	}
	return creds.OAuth.AccessToken, nil
}

type claudeUsageWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

type claudeUsageBody struct {
	FiveHour *claudeUsageWindow `json:"five_hour"`
	SevenDay *claudeUsageWindow `json:"seven_day"`
}

func (b claudeUsageBody) limits() []ClaudeLimit {
	out := []ClaudeLimit{}
	for _, w := range []struct {
		kind   string
		window *claudeUsageWindow
	}{{"session", b.FiveHour}, {"weekly", b.SevenDay}} {
		if w.window == nil || w.window.Utilization == nil {
			continue
		}
		limit := ClaudeLimit{Kind: w.kind, Percent: *w.window.Utilization}
		if at, err := time.Parse(time.RFC3339Nano, w.window.ResetsAt); err == nil {
			limit.ResetsAt = at.UnixMilli()
		}
		out = append(out, limit)
	}
	return out
}
