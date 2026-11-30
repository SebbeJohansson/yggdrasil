package hlidskjalf

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"yggdrasil/internal/alert"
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
	p := part.New(Name, tokens, env.List("YGG_CORS_ORIGINS"))
	h.Logf = p.Logf
	h.Mount(p, env.Duration("HLIDSKJALF_EVERY", time.Minute))
	defer h.Wait()
	return p.Run(ctx, where.Addr(Name))
}
