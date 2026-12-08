package sindri

// Sindri's part of a message's timeline (internal/timing). A hand-over from
// Norn carries the message's timing; the hand-over is a step, and so is each
// agent's turn, from the hand-over until it settles, with its status and
// its Claude Code session, whose calls and cost are Hliðskjálf's. What the
// agent says for it goes back to Norn with the timing.
// Norn reads the steps back at GET /v1/timings/{id}.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"yggdrasil/internal/part"
	"yggdrasil/internal/timing"
)

// AgentTiming is the message an agent is working on, and since when.
type AgentTiming struct {
	Timing string
	At     int64
}

// SetAgentTiming ties an agent to the message it now works on.
func (s *Store) SetAgentTiming(agent string, t AgentTiming) error {
	_, err := s.db.Exec(`INSERT INTO agent_timings (agent, timing, at) VALUES (?, ?, ?)
		ON CONFLICT (agent) DO UPDATE SET timing = excluded.timing, at = excluded.at`, agent, t.Timing, t.At)
	return err
}

// AgentTimingOf is the message an agent works on; nil when none.
func (s *Store) AgentTimingOf(agent string) (*AgentTiming, error) {
	var t AgentTiming
	err := s.db.QueryRow(`SELECT timing, at FROM agent_timings WHERE agent = ?`, agent).Scan(&t.Timing, &t.At)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &t, err
}

// EndAgentTiming unties an agent from its message once its turn has settled.
func (s *Store) EndAgentTiming(agent string) error {
	_, err := s.db.Exec(`DELETE FROM agent_timings WHERE agent = ?`, agent)
	return err
}

// follow keeps a hand-over as a step of the message timed on ctx, and ties
// the agents it went to to that message.
func (w *Work) follow(ctx context.Context, step string, start time.Time, err error, agents ...string) {
	id := timing.ID(ctx)
	if id == "" {
		return
	}
	s := timing.Step{Step: step, Start: start.UnixMilli(), MS: w.Store.now().Sub(start).Milliseconds(), OK: err == nil}
	if err != nil {
		text := err.Error()
		s.Error = &text
	}
	if len(agents) > 0 {
		detail := "agent " + strings.Join(agents, ", ")
		s.Detail = &detail
	}
	timing.Record(ctx, s)
	for _, agent := range agents {
		if err := w.Store.SetAgentTiming(agent, AgentTiming{Timing: id, At: w.Store.ms()}); err != nil {
			w.logf("could not tie an agent to its message: %v", err)
		}
	}
}

// timing is ctx with the timing of the message the agent works on, if any.
func (w *Work) timing(ctx context.Context, agent string) context.Context {
	t, err := w.Store.AgentTimingOf(agent)
	if err != nil || t == nil {
		return ctx
	}
	return timing.With(ctx, w.Store.Timings, t.Timing)
}

// settled keeps an agent's turn as a step of its message: from the
// hand-over until now and how it ended, and unties them. What it cost is
// Hliðskjálf's: the step names the agent's Claude Code session.
func (w *Work) settled(ctx context.Context, a *Agent, outcome, lastError string) {
	t, err := w.Store.AgentTimingOf(a.ID)
	if err != nil || t == nil {
		return
	}
	s := timing.Step{Step: "agent turn", Start: t.At, MS: w.Store.ms() - t.At, OK: outcome != "failed"}
	detail := fmt.Sprintf("%s: %s", a.ID, a.Status)
	if outcome != a.Status {
		detail += " (" + outcome + ")"
	}
	s.Detail = &detail
	if outcome == "failed" {
		why := clipped(firstNonEmpty(lastError, a.StderrTail, "the agent failed"), 300)
		s.Error = &why
	}
	if session := claudeSessionOf(a); session != "" {
		s.ClaudeSession = &session
	}
	timing.Record(ctx, s)
	if err := w.Store.EndAgentTiming(a.ID); err != nil {
		w.logf("could not untie an agent from its message: %v", err)
	}
}

func clipped(text string, n int) string {
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > n {
		return string(runes[:n-1]) + "…"
	}
	return text
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (w *Work) mountTimings(p *part.Part) {
	p.Handle("GET /v1/timings/{id}", func(rw http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !timing.Valid(id) {
			part.Error(rw, http.StatusBadRequest, "not a timing id: <conversation>.<epoch ms>")
			return
		}
		steps, err := w.Store.Timings.Steps(r.Context(), id)
		if err != nil {
			fail(rw, err)
			return
		}
		part.JSON(rw, http.StatusOK, map[string]any{"steps": steps})
	})
	p.Handle("GET /v1/perf", func(rw http.ResponseWriter, r *http.Request) {
		since, err := timing.Since(r, w.Store.now())
		if err != nil {
			part.Error(rw, http.StatusBadRequest, err.Error())
			return
		}
		samples, err := w.Store.Timings.Samples(r.Context(), since)
		if err != nil {
			fail(rw, err)
			return
		}
		part.JSON(rw, http.StatusOK, timing.Perf{Part: Name, Since: since, Stats: timing.Summarize("step", samples)})
	})
}

// claudeSessionOf is the Claude Code session an agent runs, which Hliðskjálf
// reads (its calls, tools and cost); empty for an agent on another engine.
// A Claude agent's session is the agent's own ID, in a herdr pane too.
func claudeSessionOf(a *Agent) string {
	if a.ClaudeSession || a.Engine == "herdr" {
		return a.ID
	}
	return ""
}
