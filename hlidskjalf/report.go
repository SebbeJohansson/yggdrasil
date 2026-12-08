package hlidskjalf

import (
	"database/sql"
	"strconv"
	"strings"
	"time"
)

// Totals is a sum over some API calls. Input is the uncached input; the
// whole prompt is Input + CacheRead + CacheWrite.
type Totals struct {
	Key        string `json:"key"`
	Calls      int64  `json:"calls"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheRead  int64  `json:"cacheRead"`
	CacheWrite int64  `json:"cacheWrite"`
	Thinking   int64  `json:"thinking"`
}

// UsageReport is GET /v1/usage.
type UsageReport struct {
	Since     int64    `json:"since"`
	Total     Totals   `json:"total"`
	ByDay     []Totals `json:"byDay"`
	ByModel   []Totals `json:"byModel"`
	ByProject []Totals `json:"byProject"`
	ByCaller  []Totals `json:"byCaller"`
	ByGoal    []Totals `json:"byGoal"`
	Plan      Plan     `json:"plan"`
}

// callsJoined is every call with its session and who asked for it.
const callsJoined = `calls c LEFT JOIN sessions s ON s.id = c.session LEFT JOIN attributions a ON a.session = c.session`

// Usage totals the calls from since (ms) on.
func (s *Store) Usage(since int64, zone *time.Location) (UsageReport, error) {
	r := UsageReport{Since: since}
	offset := 0
	if zone != nil {
		_, offset = s.now().In(zone).Zone()
	}
	group := func(key, order string) ([]Totals, error) {
		rows, err := s.db.Query(`SELECT `+key+` AS k, COUNT(*), SUM(c.input), SUM(c.output), SUM(c.cache_read),
			SUM(c.cache_write_5m + c.cache_write_1h), SUM(c.thinking) FROM `+callsJoined+` WHERE c.at >= ? GROUP BY k ORDER BY `+order, since)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []Totals{}
		for rows.Next() {
			var t Totals
			var key sql.NullString
			if err := rows.Scan(&key, &t.Calls, &t.Input, &t.Output, &t.CacheRead, &t.CacheWrite, &t.Thinking); err != nil {
				return nil, err
			}
			t.Key = key.String
			out = append(out, t)
		}
		return out, rows.Err()
	}
	var err error
	day := `strftime('%Y-%m-%d', (c.at / 1000) + ` + strconv.Itoa(offset) + `, 'unixepoch')`
	if r.ByDay, err = group(day, "k DESC"); err != nil {
		return r, err
	}
	if r.ByModel, err = group(`c.model`, "SUM(c.output) DESC"); err != nil {
		return r, err
	}
	if r.ByProject, err = group(`COALESCE(NULLIF(s.cwd, ''), s.project, '')`, "SUM(c.output) DESC"); err != nil {
		return r, err
	}
	if r.ByCaller, err = group(`CASE WHEN a.caller IS NULL OR a.caller = '' THEN 'you' WHEN a.feature != '' THEN a.caller || ':' || a.feature ELSE a.caller END`, "SUM(c.output) DESC"); err != nil {
		return r, err
	}
	if r.ByGoal, err = group(`CASE WHEN a.goal_id IS NULL THEN '' ELSE CAST(a.goal_id AS TEXT) END`, "k DESC"); err != nil {
		return r, err
	}
	r.Total.Key = "total"
	for _, d := range r.ByDay {
		r.Total.Calls += d.Calls
		r.Total.Input += d.Input
		r.Total.Output += d.Output
		r.Total.CacheRead += d.CacheRead
		r.Total.CacheWrite += d.CacheWrite
		r.Total.Thinking += d.Thinking
	}
	r.Plan, err = s.Plan()
	return r, err
}

// ToolTotals is one tool's calls.
type ToolTotals struct {
	Name        string `json:"name"`
	Calls       int64  `json:"calls"`
	Errors      int64  `json:"errors"`
	AvgMs       int64  `json:"avgMs"`
	MaxMs       int64  `json:"maxMs"`
	ResultBytes int64  `json:"resultBytes"`
}

// Tools totals the tool calls from since (ms) on, the most used first.
func (s *Store) Tools(since int64) ([]ToolTotals, error) {
	rows, err := s.db.Query(`SELECT name, COUNT(*), SUM(error), CAST(COALESCE(AVG(duration_ms), 0) AS INTEGER), COALESCE(MAX(duration_ms), 0), SUM(result_bytes)
		FROM tools WHERE started_at >= ? GROUP BY name ORDER BY COUNT(*) DESC, name`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ToolTotals{}
	for rows.Next() {
		var t ToolTotals
		if err := rows.Scan(&t.Name, &t.Calls, &t.Errors, &t.AvgMs, &t.MaxMs, &t.ResultBytes); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Trace is one prompt and what it led to.
type Trace struct {
	Prompt     string `json:"prompt"`
	Session    string `json:"session"`
	Title      string `json:"title,omitempty"`
	Project    string `json:"project,omitempty"`
	At         int64  `json:"at"`
	EndAt      int64  `json:"endAt"`
	Text       string `json:"text"`
	Caller     string `json:"caller"`
	Calls      int64  `json:"calls"`
	Tools      int64  `json:"tools"`
	ToolErrors int64  `json:"toolErrors"`
	Subagents  int64  `json:"subagents"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheRead  int64  `json:"cacheRead"`
	CacheWrite int64  `json:"cacheWrite"`
	Spans      []Span `json:"spans,omitempty"`
}

// Span is one API call or one tool call within a trace. A tool's parent is
// the API call that asked for it; an API call's parent is the prompt.
type Span struct {
	Kind       string `json:"kind"` // "call" or "tool"
	ID         string `json:"id"`
	Parent     string `json:"parent"`
	Agent      string `json:"agent,omitempty"`
	At         int64  `json:"at"`
	EndAt      int64  `json:"endAt,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`
	Model      string `json:"model,omitempty"`
	Input      int64  `json:"input,omitempty"`
	Output     int64  `json:"output,omitempty"`
	CacheRead  int64  `json:"cacheRead,omitempty"`
	CacheWrite int64  `json:"cacheWrite,omitempty"`
	Thinking   int64  `json:"thinking,omitempty"`
	StopReason string `json:"stopReason,omitempty"`
	Reply      string `json:"reply,omitempty"` // a call's text blocks, joined
	Name       string `json:"name,omitempty"`
	ToolInput  string `json:"toolInput,omitempty"`
	Error      bool   `json:"error,omitempty"`
	ErrorText  string `json:"errorText,omitempty"`
}

const traceSelect = `SELECT p.id, p.session, COALESCE(s.title, ''), COALESCE(NULLIF(s.cwd, ''), s.project, ''), p.at, p.text,
	CASE WHEN a.caller IS NULL OR a.caller = '' THEN 'you' WHEN a.feature != '' THEN a.caller || ':' || a.feature ELSE a.caller END,
	(SELECT COUNT(*) FROM calls WHERE prompt = p.id),
	(SELECT COUNT(*) FROM tools WHERE prompt = p.id),
	(SELECT COALESCE(SUM(error), 0) FROM tools WHERE prompt = p.id),
	(SELECT COUNT(DISTINCT agent) FROM calls WHERE prompt = p.id AND agent != ''),
	(SELECT COALESCE(SUM(input), 0) FROM calls WHERE prompt = p.id),
	(SELECT COALESCE(SUM(output), 0) FROM calls WHERE prompt = p.id),
	(SELECT COALESCE(SUM(cache_read), 0) FROM calls WHERE prompt = p.id),
	(SELECT COALESCE(SUM(cache_write_5m + cache_write_1h), 0) FROM calls WHERE prompt = p.id),
	max(p.at, COALESCE((SELECT MAX(at) FROM calls WHERE prompt = p.id), 0), COALESCE((SELECT MAX(ended_at) FROM tools WHERE prompt = p.id), 0))
	FROM prompts p LEFT JOIN sessions s ON s.id = p.session LEFT JOIN attributions a ON a.session = p.session`

func scanTrace(row interface{ Scan(...any) error }) (Trace, error) {
	var t Trace
	err := row.Scan(&t.Prompt, &t.Session, &t.Title, &t.Project, &t.At, &t.Text, &t.Caller, &t.Calls, &t.Tools, &t.ToolErrors,
		&t.Subagents, &t.Input, &t.Output, &t.CacheRead, &t.CacheWrite, &t.EndAt)
	return t, err
}

// Traces lists the prompts from since (ms) on, the latest first, with their
// texts clipped to textKeep; only one session's when session is set.
func (s *Store) Traces(since int64, limit, textKeep int, session string) ([]Trace, error) {
	rows, err := s.db.Query(traceSelect+` WHERE p.at >= ? AND (? = '' OR p.session = ?) ORDER BY p.at DESC LIMIT ?`, since, session, session, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Trace{}
	for rows.Next() {
		t, err := scanTrace(rows)
		if err != nil {
			return nil, err
		}
		t.Text = clip(strings.TrimSpace(t.Text), textKeep)
		out = append(out, t)
	}
	return out, rows.Err()
}

// Trace is one prompt with every span; false when there is no such prompt.
func (s *Store) Trace(id string) (Trace, bool, error) {
	t, err := scanTrace(s.db.QueryRow(traceSelect+` WHERE p.id = ?`, id))
	if err == sql.ErrNoRows {
		return t, false, nil
	}
	if err != nil {
		return t, false, err
	}
	t.Spans = []Span{}
	rows, err := s.db.Query(`SELECT c.message_id, c.agent, c.at, c.model, c.input, c.output, c.cache_read, c.cache_write_5m + c.cache_write_1h, c.thinking, c.stop_reason,
			COALESCE((SELECT group_concat(text, char(10)) FROM (SELECT text FROM replies WHERE message_id = c.message_id ORDER BY at, uuid)), '')
		FROM calls c WHERE c.prompt = ?`, id)
	if err != nil {
		return t, true, err
	}
	for rows.Next() {
		sp := Span{Kind: "call", Parent: id}
		if err := rows.Scan(&sp.ID, &sp.Agent, &sp.At, &sp.Model, &sp.Input, &sp.Output, &sp.CacheRead, &sp.CacheWrite, &sp.Thinking, &sp.StopReason, &sp.Reply); err != nil {
			rows.Close()
			return t, true, err
		}
		t.Spans = append(t.Spans, sp)
	}
	rows.Close()
	rows, err = s.db.Query(`SELECT id, message_id, agent, started_at, COALESCE(ended_at, 0), COALESCE(duration_ms, 0), name, input, error, error_text
		FROM tools WHERE prompt = ?`, id)
	if err != nil {
		return t, true, err
	}
	defer rows.Close()
	for rows.Next() {
		sp := Span{Kind: "tool"}
		var failed int
		if err := rows.Scan(&sp.ID, &sp.Parent, &sp.Agent, &sp.At, &sp.EndAt, &sp.DurationMs, &sp.Name, &sp.ToolInput, &failed, &sp.ErrorText); err != nil {
			return t, true, err
		}
		sp.Error = failed == 1
		t.Spans = append(t.Spans, sp)
	}
	sortSpans(t.Spans)
	return t, true, rows.Err()
}

func sortSpans(spans []Span) {
	// Insertion sort: a trace has a few hundred spans at most.
	for i := 1; i < len(spans); i++ {
		for j := i; j > 0 && (spans[j].At < spans[j-1].At || spans[j].At == spans[j-1].At && spans[j].Kind == "call" && spans[j-1].Kind == "tool"); j-- {
			spans[j], spans[j-1] = spans[j-1], spans[j]
		}
	}
}
