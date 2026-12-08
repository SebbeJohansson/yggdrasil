package norn

// A message's timeline: what Norn did for it, step by step, the model calls
// it made, the dispatch decision, and what Sindri did after the hand-over.
// The timing ID is minted in Ask (internal/timing); each step is kept as it
// ends, and GET /v1/timings/{id} puts them together.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"time"

	"yggdrasil/internal/part"
	"yggdrasil/internal/timing"
)

// inboxFor is the inbox lines for a question, timed.
func (n *Norn) inboxFor(ctx context.Context, question string, now time.Time) []string {
	timer := timing.Begin(ctx, "inbox")
	lines := n.Inbox.InboxForQuestion(question, now)
	timer.End(nil, linesDetail(lines, "not about the inbox"))
	return lines
}

// calendarFor is the calendar lines for a question, timed.
func (n *Norn) calendarFor(ctx context.Context, question string, now time.Time) []string {
	timer := timing.Begin(ctx, "calendar")
	lines := n.calendarLines(question, now)
	timer.End(nil, linesDetail(lines, "not about the calendar"))
	return lines
}

func linesDetail(lines []string, none string) string {
	if lines == nil {
		return none
	}
	return fmt.Sprintf("%d lines", len(lines))
}

// endMessage keeps the whole message as one step: how long it took, and what handled it.
func endMessage(ctx context.Context, start time.Time, response AskResponse, err error) {
	s := timing.Step{Step: "message", Start: start.UnixMilli(), MS: time.Since(start).Milliseconds(), OK: err == nil}
	if err != nil {
		text := err.Error()
		s.Error = &text
	} else if response.Via != "" {
		s.Detail = &response.Via
	}
	timing.Record(ctx, s)
}

// Timeline is GET /v1/timings/{id}: one message from start to end.
type Timeline struct {
	ID      string `json:"id"`
	Session string `json:"session"`
	// At is when the message came in (epoch ms).
	At      int64   `json:"at"`
	Message *string `json:"message"`
	Via     *string `json:"via"`
	// Decision is the dispatcher's, when it decided.
	Decision *DecisionView `json:"decision"`
	// Steps is every step in every part, model calls included, in the order they started.
	Steps []timing.Step `json:"steps"`
	// Sindri is why Sindri's steps are missing; nil when they are not.
	Sindri *string `json:"sindri"`
}

// TimedTurn is your message that started a timing; nil when there is none.
func (s *Store) TimedTurn(ctx context.Context, id string) (*Turn, error) {
	var t Turn
	err := s.db.QueryRowContext(ctx, `SELECT id, role, content, at, author, label, decision, via, timing FROM turns
		WHERE timing = ? AND role = 'user' AND author IS NULL ORDER BY id LIMIT 1`, id).
		Scan(&t.ID, &t.Role, &t.Content, &t.At, &t.Author, &t.Label, &t.Decision, &t.Via, &t.Timing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &t, err
}

const decisionColumns = `id, at, session, message, source, coalesce(model, 'null'), decision, coalesce(guards, '[]'), ms, coalesce(correction, 'null'), coalesce(shadow, 'null')`

// DecisionsIn is a conversation's decisions, by id.
func (s *Store) DecisionsIn(ctx context.Context, session string) (map[int64]DecisionRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+decisionColumns+` FROM decisions WHERE session = ?`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[int64]DecisionRow{}
	for rows.Next() {
		var d DecisionRow
		var model, decision, guards, correction, shadow string
		if err := rows.Scan(&d.ID, &d.At, &d.Session, &d.Message, &d.Source, &model, &decision, &guards, &d.MS, &correction, &shadow); err != nil {
			return nil, err
		}
		d.Model, d.Decision, d.Guards, d.Correction = json.RawMessage(model), json.RawMessage(decision), json.RawMessage(guards), json.RawMessage(correction)
		d.Shadow = json.RawMessage(shadow)
		found[d.ID] = d
	}
	return found, rows.Err()
}

// CallStep is a model call as a step of its message.
func CallStep(c StoredCall) timing.Step {
	detail := c.Backend + " · " + c.Model
	s := timing.Step{Part: Name, Step: "model: " + c.Purpose, Start: c.At, MS: c.TotalMS, OK: c.Error == nil, Error: c.Error, Detail: &detail}
	if c.PromptTokens != nil || c.OutputTokens != nil {
		tokens := 0
		if c.PromptTokens != nil {
			tokens += *c.PromptTokens
		}
		if c.OutputTokens != nil {
			tokens += *c.OutputTokens
		}
		s.Tokens = &tokens
	}
	return s
}

// Timing is Sindri's steps for a message.
func (c *SindriClient) Timing(ctx context.Context, id string) ([]timing.Step, error) {
	var body struct {
		Steps []timing.Step `json:"steps"`
	}
	if err := c.call(ctx, http.MethodGet, "/v1/timings/"+url.PathEscape(id), nil, &body); err != nil {
		return nil, err
	}
	return body.Steps, nil
}

// MessageTimeline puts a message's timing together; nil when nothing is known about it.
func (n *Norn) MessageTimeline(ctx context.Context, id string) (*Timeline, error) {
	session, at, _ := timing.Split(id)
	t := &Timeline{ID: id, Session: session, At: at, Steps: []timing.Step{}}
	steps, err := n.Store.Timings.Steps(ctx, id)
	if err != nil {
		return nil, err
	}
	t.Steps = append(t.Steps, steps...)
	calls, err := n.Store.Calls(ctx, session)
	if err != nil {
		return nil, err
	}
	for _, c := range calls {
		if c.Exchange != nil && *c.Exchange == at {
			t.Steps = append(t.Steps, CallStep(c))
		}
	}
	turn, err := n.Store.TimedTurn(ctx, id)
	if err != nil {
		return nil, err
	}
	if turn == nil && len(t.Steps) == 0 {
		return nil, nil
	}
	if turn != nil {
		t.Message, t.Via = &turn.Content, turn.Via
		if turn.Decision != nil {
			decisions, err := n.Store.DecisionsIn(ctx, session)
			if err != nil {
				return nil, err
			}
			if row, ok := decisions[*turn.Decision]; ok {
				view := ViewDecision(row)
				t.Decision = &view
			}
		}
	}
	if n.Sindri.On() {
		theirs, err := n.Sindri.Timing(ctx, id)
		if err != nil {
			why := err.Error()
			t.Sindri = &why
		}
		t.Steps = append(t.Steps, theirs...)
	}
	sort.SliceStable(t.Steps, func(i, j int) bool { return t.Steps[i].Start < t.Steps[j].Start })
	return t, nil
}

func (n *Norn) timingRoute(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !timing.Valid(id) {
		part.Error(w, http.StatusBadRequest, "not a timing id: <conversation>.<epoch ms>")
		return
	}
	timeline, err := n.MessageTimeline(r.Context(), id)
	if err != nil {
		n.fail(w, err)
		return
	}
	if timeline == nil {
		part.Error(w, http.StatusNotFound, "nothing is known about that message")
		return
	}
	part.JSON(w, http.StatusOK, timeline)
}

// CallSamples is every model call since a time (epoch ms), by purpose, for timing.Summarize.
func (s *Store) CallSamples(ctx context.Context, since int64) ([]timing.Sample, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT purpose, backend || ' · ' || model, total_ms, error IS NULL,
		CASE WHEN prompt_tokens IS NULL AND output_tokens IS NULL THEN NULL ELSE coalesce(prompt_tokens, 0) + coalesce(output_tokens, 0) END
		FROM llm_calls WHERE at >= ?`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	samples := []timing.Sample{}
	for rows.Next() {
		var sample timing.Sample
		if err := rows.Scan(&sample.Name, &sample.Detail, &sample.MS, &sample.OK, &sample.Tokens); err != nil {
			return nil, err
		}
		samples = append(samples, sample)
	}
	return samples, rows.Err()
}

// Perf is how Norn did since a time: its steps, and its model calls by purpose.
func (n *Norn) Perf(ctx context.Context, since int64) (timing.Perf, error) {
	perf := timing.Perf{Part: Name, Since: since}
	steps, err := n.Store.Timings.Samples(ctx, since)
	if err != nil {
		return perf, err
	}
	calls, err := n.Store.CallSamples(ctx, since)
	if err != nil {
		return perf, err
	}
	perf.Stats = append(timing.Summarize("step", steps), timing.Summarize("model", calls)...)
	return perf, nil
}

func (n *Norn) mountTimings(p *part.Part) {
	p.Handle("GET /v1/timings/{id}", n.timingRoute)
	p.Handle("GET /v1/perf", func(w http.ResponseWriter, r *http.Request) {
		since, err := timing.Since(r, time.Now())
		if err != nil {
			part.Error(w, http.StatusBadRequest, err.Error())
			return
		}
		perf, err := n.Perf(r.Context(), since)
		if err != nil {
			n.fail(w, err)
			return
		}
		part.JSON(w, http.StatusOK, perf)
	})
}
