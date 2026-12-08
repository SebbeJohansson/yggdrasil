package hlidskjalf

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"yggdrasil/internal/alert"
	"yggdrasil/internal/call"
	"yggdrasil/internal/env"
	"yggdrasil/internal/part"
	"yggdrasil/internal/where"
)

// Main runs Hliðskjálf until ctx ends. It is a host unit: it reads your
// Claude Code transcripts. Settings:
//
//	HLIDSKJALF_ADDR      listen address (127.0.0.1:8784)
//	HLIDSKJALF_TOKENS    who may call it: owner=…,sindri=…
//	HLIDSKJALF_DB        its database (~/.local/state/yggdrasil/hlidskjalf.db)
//	HLIDSKJALF_EVERY     how often the transcripts are read (1m); the hooks also ask
//	HLIDSKJALF_ALERT_AT  the share of a plan window, in percent, that raises claude-usage (80; 0 is off)
//	CLAUDE_PROJECTS      Claude Code's transcripts (~/.claude/projects)
//	HLIDSKJALF_LEARN     on: Haiku reads quiet sessions for learnings, through Sindri (on; off stops it)
//	SINDRI_TOKEN         Hliðskjálf's token at Sindri, for learning; without it learning is off
//	SINDRI_ROOTS         where your projects are, colon separated (~/projects), to name a session's project
//	TIME_ZONE            yours (Europe/Stockholm), for the days
//	YGG_GJALLAR_URL      Gjallar; GJALLAR_TOKEN is Hliðskjálf's token there
func Main(ctx context.Context) error {
	tokens, err := env.Tokens("HLIDSKJALF_TOKENS")
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return fmt.Errorf("HLIDSKJALF_TOKENS is empty: set at least owner=<token>")
	}
	home, _ := os.UserHomeDir()
	zone, err := time.LoadLocation(env.String("TIME_ZONE", "Europe/Stockholm"))
	if err != nil {
		return fmt.Errorf("TIME_ZONE: %w", err)
	}
	alertAt, err := strconv.ParseFloat(env.String("HLIDSKJALF_ALERT_AT", "80"), 64)
	if err != nil {
		return fmt.Errorf("HLIDSKJALF_ALERT_AT: %w", err)
	}
	store, err := OpenStore(env.String("HLIDSKJALF_DB", filepath.Join(home, ".local/state/yggdrasil/hlidskjalf.db")))
	if err != nil {
		return fmt.Errorf("HLIDSKJALF_DB: %w", err)
	}
	defer store.Close()
	h := New(store, env.String("CLAUDE_PROJECTS", filepath.Join(home, ".claude/projects")),
		alert.NewClient(where.URL("gjallar"), env.String("GJALLAR_TOKEN", "")))
	h.Zone, h.AlertAt = zone, alertAt
	h.Roots = strings.Split(env.String("SINDRI_ROOTS", filepath.Join(home, "projects")), ":")
	if sindri := call.New("sindri", where.URL("sindri"), env.String("SINDRI_TOKEN", ""), 4*time.Minute); sindri.On() && env.String("HLIDSKJALF_LEARN", "on") != "off" {
		h.Complete = func(ctx context.Context, system, prompt, session string) (string, error) {
			var answer struct {
				Text string `json:"text"`
			}
			err := sindri.Do(ctx, "POST", "/v1/complete", map[string]any{"system": system, "prompt": prompt, "model": "haiku", "feature": "learn"}, &answer)
			return answer.Text, err
		}
	}
	p := part.New(Name, tokens, env.List("YGG_CORS_ORIGINS"))
	h.Logf = p.Logf
	h.Mount(p, env.Duration("HLIDSKJALF_EVERY", time.Minute))
	defer h.Wait()
	return p.Run(ctx, where.Addr(Name))
}
