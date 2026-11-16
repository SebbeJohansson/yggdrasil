// Package trace follows one message through the parts. Norn mints an ID when
// the message comes in; inside a part it rides on the context, and between
// parts in the X-Ygg-Trace header. Each part times what it does for the
// message (a step) and keeps the steps in a small table in its own database.
// GET /v1/traces/{id} on Norn puts them together into the message's
// timeline, and the same records, grouped, are each part's GET /v1/perf.
//
// The ID is the conversation and the time the message came in, which is also
// how the model calls are kept (llm.WithExchange), so Norn finds a message's
// calls from its ID alone.
package trace

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

// Header carries the ID from one part to the next.
const Header = "X-Ygg-Trace"

// Keep is how long steps are kept.
const Keep = 30 * 24 * time.Hour

var pattern = regexp.MustCompile(`^([\w-]{1,64})\.(\d{1,16})$`)

// NewID is the ID of the message that came into a conversation at a time.
func NewID(session string, at time.Time) string {
	return session + "." + strconv.FormatInt(at.UnixMilli(), 10)
}

// Valid is whether id is a trace ID.
func Valid(id string) bool { return pattern.MatchString(id) }

// Split is the conversation and the time (epoch ms) in an ID.
func Split(id string) (session string, at int64, ok bool) {
	match := pattern.FindStringSubmatch(id)
	if match == nil {
		return "", 0, false
	}
	at, err := strconv.ParseInt(match[2], 10, 64)
	return match[1], at, err == nil
}

// Step is one timed piece of work for a message.
type Step struct {
	Part  string `json:"part"`
	Step  string `json:"step"`
	Start int64  `json:"start"`
	MS    int64  `json:"ms"`
	OK    bool   `json:"ok"`
	// Error is what went wrong; nil when it went fine.
	Error  *string `json:"error"`
	Detail *string `json:"detail"`
	// CostUSD is what an agent's turn cost, where a step has a cost.
	CostUSD *float64 `json:"costUsd"`
	// Tokens is a model call's tokens in and out.
	Tokens *int `json:"tokens"`
}

// Recorder keeps one part's steps.
type Recorder struct {
	Part string
	db   *sql.DB
	now  func() time.Time
	// Warn is told when a step could not be kept; nil is quiet.
	Warn func(format string, args ...any)
}

const schema = `
CREATE TABLE IF NOT EXISTS steps (
	id INTEGER PRIMARY KEY,
	trace TEXT NOT NULL,
	step TEXT NOT NULL,
	start INTEGER NOT NULL,
	ms INTEGER NOT NULL,
	ok INTEGER NOT NULL,
	error TEXT,
	detail TEXT,
	cost REAL
);
CREATE INDEX IF NOT EXISTS steps_by_trace ON steps (trace);
CREATE INDEX IF NOT EXISTS steps_by_start ON steps (start);
`

// Open keeps part's steps in db, making the table if it is not there.
func Open(db *sql.DB, part string) (*Recorder, error) {
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("steps table: %w", err)
	}
	return &Recorder{Part: part, db: db, now: time.Now}, nil
}

// Add keeps a step, and drops steps older than Keep.
func (r *Recorder) Add(ctx context.Context, trace string, s Step) error {
	ok := 0
	if s.OK {
		ok = 1
	}
	if _, err := r.db.ExecContext(ctx, `INSERT INTO steps (trace, step, start, ms, ok, error, detail, cost) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		trace, s.Step, s.Start, s.MS, ok, s.Error, s.Detail, s.CostUSD); err != nil {
		return err
	}
	_, err := r.db.ExecContext(ctx, `DELETE FROM steps WHERE start < ?`, r.now().Add(-Keep).UnixMilli())
	return err
}

// Steps is a trace's steps in this part, in the order they started.
func (r *Recorder) Steps(ctx context.Context, trace string) ([]Step, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT step, start, ms, ok, error, detail, cost FROM steps WHERE trace = ? ORDER BY start, id`, trace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	steps := []Step{}
	for rows.Next() {
		s := Step{Part: r.Part}
		if err := rows.Scan(&s.Step, &s.Start, &s.MS, &s.OK, &s.Error, &s.Detail, &s.CostUSD); err != nil {
			return nil, err
		}
		steps = append(steps, s)
	}
	return steps, rows.Err()
}

// --- on the context -------------------------------------------------------------

type key struct{}

// Trace is the message a request or a piece of work is for.
type Trace struct {
	// ID is empty while the trace is open and not yet named.
	ID  string
	rec *Recorder
}

// With marks ctx as work for the message id, kept by rec.
func With(ctx context.Context, rec *Recorder, id string) context.Context {
	return context.WithValue(ctx, key{}, &Trace{ID: id, rec: rec})
}

// Opened starts a trace whose ID is not known yet: a route opens it before
// the code that knows the conversation names it (Name).
func Opened(ctx context.Context, rec *Recorder) (context.Context, *Trace) {
	t := &Trace{rec: rec}
	return context.WithValue(ctx, key{}, t), t
}

// Name gives the open trace on ctx its ID, or starts a trace with that ID
// when there is none open.
func Name(ctx context.Context, rec *Recorder, id string) context.Context {
	if t, ok := ctx.Value(key{}).(*Trace); ok && t.ID == "" {
		t.ID = id
		if t.rec == nil {
			t.rec = rec
		}
		return ctx
	}
	return With(ctx, rec, id)
}

// ID is the trace ctx carries; empty for none.
func ID(ctx context.Context) string {
	if t, ok := ctx.Value(key{}).(*Trace); ok {
		return t.ID
	}
	return ""
}

// Detach is a context that outlives ctx (for work in the background) and
// carries its trace.
func Detach(ctx context.Context) context.Context {
	detached := context.Background()
	if t, ok := ctx.Value(key{}).(*Trace); ok {
		detached = context.WithValue(detached, key{}, t)
	}
	return detached
}

// FromRequest is the request's context with the trace its header names,
// kept by rec. A missing or malformed header, or no rec, leaves it as it is.
func FromRequest(r *http.Request, rec *Recorder) context.Context {
	id := r.Header.Get(Header)
	if rec == nil || !Valid(id) {
		return r.Context()
	}
	return With(r.Context(), rec, id)
}

// Pass sets the header on a request to another part, when ctx has a trace.
func Pass(ctx context.Context, request *http.Request) {
	if id := ID(ctx); id != "" {
		request.Header.Set(Header, id)
	}
}

// Timer is a step being timed.
type Timer struct {
	ctx   context.Context
	t     *Trace
	step  string
	start time.Time
}

// Begin starts timing a step. Without a trace on ctx it times nothing, and
// End does nothing.
func Begin(ctx context.Context, step string) *Timer {
	t, ok := ctx.Value(key{}).(*Trace)
	if !ok || t.ID == "" || t.rec == nil {
		return nil
	}
	return &Timer{ctx: ctx, t: t, step: step, start: t.rec.now()}
}

// End keeps the step: failed when err is not nil, with a detail when there is one.
func (t *Timer) End(err error, detail string) {
	t.EndCost(err, detail, nil)
}

// EndCost is End with what the step cost.
func (t *Timer) EndCost(err error, detail string, cost *float64) {
	if t == nil {
		return
	}
	s := Step{Step: t.step, Start: t.start.UnixMilli(), MS: t.t.rec.now().Sub(t.start).Milliseconds(), OK: err == nil, CostUSD: cost}
	if err != nil {
		text := err.Error()
		s.Error = &text
	}
	if detail != "" {
		s.Detail = &detail
	}
	Record(t.ctx, s)
}

// Record keeps a step timed elsewhere for the trace on ctx.
func Record(ctx context.Context, s Step) {
	t, ok := ctx.Value(key{}).(*Trace)
	if !ok || t.ID == "" || t.rec == nil {
		return
	}
	if err := t.rec.Add(context.WithoutCancel(ctx), t.ID, s); err != nil && t.rec.Warn != nil {
		t.rec.Warn("could not keep a step: %v", err)
	}
}
