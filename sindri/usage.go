package sindri

// The usage ledger, for Claude and Copilot alike: every agent turn, every
// POST /v1/complete call, and every call a paired device reports (POST
// /v1/usage) is written down with its engine, model, tokens (input with its
// cache reads and writes, output, reasoning), what it cost (Claude's
// API-equivalent dollars, Copilot's AI credits) and who asked: the goal and
// the Ask conversation, the agent, the caller and feature for a one-shot
// answer. GET /v1/usage answers totals by day, goal, caller, engine, model and
// agent, for everything or for one goal or one conversation, with Claude's
// share of the plan's window and Copilot's credits this month. When Claude's
// tokens in the window pass 80% of SINDRI_USAGE_BUDGET, `claude-usage`
// (warning) is raised in Gjallar, and resolved when the share falls again.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"yggdrasil/internal/alert"
	"yggdrasil/internal/call"
	"yggdrasil/internal/part"
)

const usageSchema = `
CREATE TABLE IF NOT EXISTS usage (
	id INTEGER PRIMARY KEY,
	at INTEGER NOT NULL,
	source TEXT NOT NULL,
	caller TEXT NOT NULL DEFAULT '',
	feature TEXT NOT NULL DEFAULT '',
	agent TEXT NOT NULL DEFAULT '',
	goal_id INTEGER,
	model TEXT NOT NULL DEFAULT '',
	tokens_in INTEGER NOT NULL DEFAULT 0,
	tokens_out INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS usage_by_at ON usage (at);
`

// usageColumns were added after the table was first made. Rows from before
// them were Claude's: nothing else was written down then.
var usageColumns = []string{
	`ALTER TABLE usage ADD COLUMN engine TEXT NOT NULL DEFAULT 'claude'`,
	`ALTER TABLE usage ADD COLUMN session TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE usage ADD COLUMN device TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE usage ADD COLUMN ref TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE usage ADD COLUMN cache_read INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE usage ADD COLUMN cache_write INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE usage ADD COLUMN reasoning INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE usage ADD COLUMN credits REAL NOT NULL DEFAULT 0`,
}

const usageIndexes = `
CREATE INDEX IF NOT EXISTS usage_by_goal ON usage (goal_id);
CREATE INDEX IF NOT EXISTS usage_by_session ON usage (session);
CREATE UNIQUE INDEX IF NOT EXISTS usage_by_ref ON usage (device, ref) WHERE ref != '';
`

// UsageAlertShare is the share of the budget at which the alert is raised.
const UsageAlertShare = 0.8

// UsageEntry is one turn or one call.
type UsageEntry struct {
	At     int64  `json:"at"`
	Source string `json:"source"` // "agent", "complete" or "device"
	// Engine is "claude" or "copilot".
	Engine  string `json:"engine"`
	Caller  string `json:"caller,omitempty"`
	Feature string `json:"feature,omitempty"`
	Agent   string `json:"agent,omitempty"`
	GoalID  int64  `json:"goalId,omitempty"`
	// Session is the Norn conversation it was for; empty when none.
	Session string `json:"session,omitempty"`
	// Device is the paired device that reported it; empty for this machine.
	Device string `json:"device,omitempty"`
	// Ref is the device's own id for it, so a report sent twice counts once.
	Ref   string `json:"ref,omitempty"`
	Model string `json:"model,omitempty"`
	// Purpose is "checks" for what verified a goal, else "development"; set when reported.
	Purpose string `json:"purpose,omitempty"`
	// TokensIn is all the input, CacheRead and CacheWrite included.
	TokensIn   int64 `json:"tokensIn"`
	CacheRead  int64 `json:"cacheRead,omitempty"`
	CacheWrite int64 `json:"cacheWrite,omitempty"`
	TokensOut  int64 `json:"tokensOut"`
	Reasoning  int64 `json:"reasoning,omitempty"`
	// CostUSD is Claude's API-equivalent cost; Credits is Copilot's AI credits.
	CostUSD float64 `json:"costUsd,omitempty"`
	Credits float64 `json:"credits,omitempty"`
	// ClaudeSession is the Claude Code session the turn or call ran in, for
	// Hliðskjálf, which reads the session's transcript.
	ClaudeSession string `json:"-"`
}

// UsageTotal is a sum over some entries.
type UsageTotal struct {
	Key        string  `json:"key"`
	Calls      int     `json:"calls"`
	TokensIn   int64   `json:"tokensIn"`
	CacheRead  int64   `json:"cacheRead"`
	CacheWrite int64   `json:"cacheWrite"`
	TokensOut  int64   `json:"tokensOut"`
	Reasoning  int64   `json:"reasoning"`
	CostUSD    float64 `json:"costUsd"`
	Credits    float64 `json:"credits"`
}

func (t *UsageTotal) add(o UsageTotal) {
	t.Calls += o.Calls
	t.TokensIn += o.TokensIn
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
	t.TokensOut += o.TokensOut
	t.Reasoning += o.Reasoning
	t.CostUSD += o.CostUSD
	t.Credits += o.Credits
}

// UsageFilter narrows a report to one goal or one conversation.
type UsageFilter struct {
	Since   int64
	GoalID  int64
	Session string
}

// UsageReport is GET /v1/usage.
type UsageReport struct {
	Since   int64        `json:"since"`
	GoalID  int64        `json:"goalId,omitempty"`
	Session string       `json:"session,omitempty"`
	Total   UsageTotal   `json:"total"`
	ByDay   []UsageTotal `json:"byDay"`
	ByGoal  []UsageTotal `json:"byGoal"`
	// ByCaller is the agents ("agent"), each part that asked for answers
	// ("norn", with ":feature" when it said) and each device ("device:<name>").
	ByCaller []UsageTotal `json:"byCaller"`
	ByEngine []UsageTotal `json:"byEngine"`
	ByModel  []UsageTotal `json:"byModel"`
	// ByAgent is each agent's turns, keyed by its id.
	ByAgent []UsageTotal `json:"byAgent"`
	// ByPurpose splits a goal's usage into "development" and "checks", both
	// present, summing to Total; left out when the report is not for one goal.
	ByPurpose []UsageTotal `json:"byPurpose,omitempty"`
	// Recent is the newest entries, only for one goal or conversation.
	Recent  []UsageEntry `json:"recent,omitempty"`
	Window  UsageWindow  `json:"window"`
	Copilot CopilotMonth `json:"copilot"`
	// ClaudeLimits is Claude's own count of the plan's limits; nil when unknown.
	ClaudeLimits *ClaudeLimits `json:"claudeLimits,omitempty"`
}

// UsageWindow is Claude's plan window: tokens used in it against the budget.
type UsageWindow struct {
	Hours  float64 `json:"hours"`
	Tokens int64   `json:"tokens"`
	Budget int64   `json:"budget,omitempty"`
	// Share is Tokens/Budget; 0 when no budget is set.
	Share float64 `json:"share"`
}

// CopilotMonth is Copilot's AI credits used this calendar month.
type CopilotMonth struct {
	Month   string  `json:"month"`
	Credits float64 `json:"credits"`
	Tokens  int64   `json:"tokens"`
	Budget  float64 `json:"budget,omitempty"`
	// Share is Credits/Budget; 0 when no budget is set.
	Share float64 `json:"share"`
	// LastAt is Copilot's newest call ever, in milliseconds; 0 when none.
	LastAt int64 `json:"lastAt,omitempty"`
}

// Usage keeps the ledger.
type Usage struct {
	Store *Store
	// Gjallar gets the alert; nil is off.
	Gjallar *alert.Client
	// Budget is the Claude tokens the plan allows in one Window; 0 turns the alert off.
	Budget int64
	Window time.Duration
	// CopilotBudget is the AI credits Copilot allows in a month; 0 is no share.
	CopilotBudget float64
	// Limits reads Claude's plan limits; nil leaves them out.
	Limits *ClaudeLimitsReader
	Logf   func(string, ...any)
	raised bool
	// Hlidskjalf is told who asked for each Claude Code session; nil or not
	// set up is off.
	Hlidskjalf *call.Part
}

// migrateUsage adds the columns and indexes made since the table was.
func migrateUsage(store *Store) error {
	for _, statement := range usageColumns {
		_, _ = store.db.Exec(statement) // an error means it is already there
	}
	_, err := store.db.Exec(usageIndexes)
	return err
}

// Record writes one entry down and looks at the window.
func (u *Usage) Record(e UsageEntry) {
	if u == nil || u.Store == nil || e.TokensIn+e.TokensOut == 0 && e.CostUSD == 0 && e.Credits == 0 {
		return
	}
	if e.At == 0 {
		e.At = u.Store.ms()
	}
	if e.Engine == "" {
		e.Engine = "claude"
	}
	if e.GoalID == 0 && e.Agent != "" {
		_ = u.Store.db.QueryRow(`SELECT goal_id FROM check_agents WHERE agent = ?`, e.Agent).Scan(&e.GoalID)
	}
	if e.GoalID == 0 && e.Agent != "" {
		_ = u.Store.db.QueryRow(`SELECT goal_id FROM tasks WHERE agent = ? AND goal_id IS NOT NULL ORDER BY id DESC LIMIT 1`, e.Agent).Scan(&e.GoalID)
	}
	if e.GoalID == 0 {
		e.GoalID = goalOfSession(e.Session)
	}
	var goal any
	if e.GoalID != 0 {
		goal = e.GoalID
	}
	if _, err := u.Store.db.Exec(`INSERT OR IGNORE INTO usage (at, source, engine, caller, feature, agent, goal_id, session, device, ref, model,
		tokens_in, cache_read, cache_write, tokens_out, reasoning, cost_usd, credits) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.At, e.Source, e.Engine, e.Caller, e.Feature, e.Agent, goal, e.Session, e.Device, e.Ref, e.Model,
		e.TokensIn, e.CacheRead, e.CacheWrite, e.TokensOut, e.Reasoning, e.CostUSD, e.Credits); err != nil {
		u.logf("usage: %v", err)
		return
	}
	u.attribute(e)
	if e.Engine == "claude" {
		u.check()
	}
}

// goalOfSession is the goal a goal's conversation ("goal-<id>") is for; 0 for any other.
func goalOfSession(session string) int64 {
	id, _ := strconv.ParseInt(strings.TrimPrefix(session, "goal-"), 10, 64)
	if !strings.HasPrefix(session, "goal-") || id <= 0 {
		return 0
	}
	return id
}

// attribute tells Hliðskjálf who asked for the session: "agent" with the
// goal for an agent's turn, the part and feature for a one-shot answer.
func (u *Usage) attribute(e UsageEntry) {
	if e.ClaudeSession == "" || !u.Hlidskjalf.On() {
		return
	}
	caller := e.Caller
	if e.Source == "agent" {
		caller = "agent"
	}
	body := map[string]any{"session": e.ClaudeSession, "caller": caller, "feature": e.Feature, "agent": e.Agent}
	if e.GoalID != 0 {
		body["goalId"] = e.GoalID
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := u.Hlidskjalf.Do(ctx, http.MethodPost, "/v1/attribute", body, nil); err != nil {
			u.logf("usage: telling Hliðskjálf: %v", err)
		}
	}()
}

func (u *Usage) logf(format string, args ...any) {
	if u.Logf != nil {
		u.Logf(format, args...)
	}
}

func (u *Usage) window() time.Duration {
	if u.Window <= 0 {
		return 5 * time.Hour
	}
	return u.Window
}

const usageSums = `COUNT(*), SUM(tokens_in), SUM(cache_read), SUM(cache_write), SUM(tokens_out), SUM(reasoning), SUM(cost_usd), SUM(credits)`

// Report totals the ledger from f.Since on, for one goal or conversation when f says.
func (u *Usage) Report(f UsageFilter) (UsageReport, error) {
	r := UsageReport{Since: f.Since, GoalID: f.GoalID, Session: f.Session}
	where, args := `at >= ?`, []any{f.Since}
	if f.GoalID != 0 {
		where += ` AND goal_id = ?`
		args = append(args, f.GoalID)
	}
	if f.Session != "" {
		where += ` AND session = ?`
		args = append(args, f.Session)
	}
	group := func(key string) ([]UsageTotal, error) {
		rows, err := u.Store.db.Query(`SELECT `+key+` AS k, `+usageSums+` FROM usage WHERE `+where+` GROUP BY k ORDER BY k DESC`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []UsageTotal{}
		for rows.Next() {
			var t UsageTotal
			if err := rows.Scan(&t.Key, &t.Calls, &t.TokensIn, &t.CacheRead, &t.CacheWrite, &t.TokensOut, &t.Reasoning, &t.CostUSD, &t.Credits); err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, rows.Err()
	}
	groups := []struct {
		into *[]UsageTotal
		key  string
	}{
		{&r.ByDay, `strftime('%Y-%m-%d', at/1000, 'unixepoch', 'localtime')`},
		{&r.ByGoal, `CASE WHEN goal_id IS NULL THEN '' ELSE CAST(goal_id AS TEXT) END`},
		{&r.ByCaller, `CASE WHEN source = 'agent' THEN 'agent' WHEN source = 'device' THEN 'device:' || device WHEN feature != '' THEN caller || ':' || feature ELSE caller END`},
		{&r.ByEngine, `engine`},
		{&r.ByModel, `model`},
		{&r.ByAgent, `agent`},
		{&r.ByPurpose, usagePurposeSQL},
	}
	for _, g := range groups {
		totals, err := group(g.key)
		if err != nil {
			return r, err
		}
		*g.into = totals
	}
	if f.GoalID != 0 {
		r.ByPurpose = withPurposes(r.ByPurpose)
	} else {
		r.ByPurpose = nil
	}
	// No agent is not an agent.
	agents := r.ByAgent[:0]
	for _, t := range r.ByAgent {
		if t.Key != "" {
			agents = append(agents, t)
		}
	}
	r.ByAgent = agents
	for _, d := range r.ByDay {
		r.Total.add(d)
	}
	r.Total.Key = "total"
	if f.GoalID != 0 || f.Session != "" {
		recent, err := u.recent(where, args, 50)
		if err != nil {
			return r, err
		}
		r.Recent = recent
	}
	r.Window = u.windowNow()
	r.Copilot = u.copilotMonth()
	r.ClaudeLimits = u.Limits.Latest()
	return r, nil
}

// usagePurposeSQL is what an entry was for: checks for the fresh agents that
// verify a goal and for calls whose feature is a check, development otherwise.
const usagePurposeSQL = `CASE WHEN agent IN (SELECT agent FROM check_agents) OR feature IN ('check', 'checks', 'verify') THEN 'checks' ELSE 'development' END`

// withPurposes always has both purposes, development first.
func withPurposes(in []UsageTotal) []UsageTotal {
	out := []UsageTotal{{Key: "development"}, {Key: "checks"}}
	for _, t := range in {
		if t.Key == "checks" {
			out[1] = t
		} else {
			out[0] = t
		}
	}
	return out
}

func (u *Usage) recent(where string, args []any, limit int) ([]UsageEntry, error) {
	rows, err := u.Store.db.Query(`SELECT at, source, engine, caller, feature, agent, COALESCE(goal_id, 0), session, device, model, `+usagePurposeSQL+`,
		tokens_in, cache_read, cache_write, tokens_out, reasoning, cost_usd, credits FROM usage WHERE `+where+` ORDER BY at DESC, id DESC LIMIT `+strconv.Itoa(limit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageEntry{}
	for rows.Next() {
		var e UsageEntry
		if err := rows.Scan(&e.At, &e.Source, &e.Engine, &e.Caller, &e.Feature, &e.Agent, &e.GoalID, &e.Session, &e.Device, &e.Model, &e.Purpose,
			&e.TokensIn, &e.CacheRead, &e.CacheWrite, &e.TokensOut, &e.Reasoning, &e.CostUSD, &e.Credits); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (u *Usage) windowNow() UsageWindow {
	w := UsageWindow{Hours: u.window().Hours(), Budget: u.Budget}
	from := u.Store.now().Add(-u.window()).UnixMilli()
	_ = u.Store.db.QueryRow(`SELECT COALESCE(SUM(tokens_in + tokens_out), 0) FROM usage WHERE engine = 'claude' AND at >= ?`, from).Scan(&w.Tokens)
	if u.Budget > 0 {
		w.Share = float64(w.Tokens) / float64(u.Budget)
	}
	return w
}

func (u *Usage) copilotMonth() CopilotMonth {
	now := u.Store.now()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	c := CopilotMonth{Month: start.Format("2006-01"), Budget: u.CopilotBudget}
	_ = u.Store.db.QueryRow(`SELECT COALESCE(SUM(credits), 0), COALESCE(SUM(tokens_in + tokens_out), 0) FROM usage WHERE engine = 'copilot' AND at >= ?`,
		start.UnixMilli()).Scan(&c.Credits, &c.Tokens)
	_ = u.Store.db.QueryRow(`SELECT COALESCE(MAX(at), 0) FROM usage WHERE engine = 'copilot'`).Scan(&c.LastAt)
	if u.CopilotBudget > 0 {
		c.Share = c.Credits / u.CopilotBudget
	}
	return c
}

// check raises or resolves the alert by the share of the window used.
func (u *Usage) check() {
	if u.Budget <= 0 || u.Gjallar == nil {
		return
	}
	w := u.windowNow()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if w.Share >= UsageAlertShare {
		err := u.Gjallar.Raise(ctx, alert.Raise{Key: "claude-usage", Severity: alert.Warning,
			Title:  "Claude usage is at " + strconv.Itoa(int(w.Share*100)) + "% of the plan's window",
			Detail: strconv.FormatInt(w.Tokens, 10) + " of " + strconv.FormatInt(w.Budget, 10) + " tokens in the last " + u.window().String() + ". See ygg usage."})
		u.raised = err == nil
		return
	}
	if u.raised {
		if err := u.Gjallar.Resolve(ctx, "claude-usage"); err == nil {
			u.raised = false
		}
	}
}

// claudeTokens reads the model and tokens out of `claude -p --output-format json`.
func claudeTokens(out []byte) UsageEntry {
	var raw struct {
		Cost   float64                    `json:"total_cost_usd"`
		Usage  json.RawMessage            `json:"usage"`
		Models map[string]json.RawMessage `json:"modelUsage"`
	}
	if json.Unmarshal(bytes.TrimSpace(out), &raw) != nil {
		return UsageEntry{}
	}
	e := claudeUsage(raw.Usage)
	e.Engine, e.CostUSD = "claude", raw.Cost
	for name := range raw.Models {
		e.Model = name
		break
	}
	return e
}

// claudeUsage reads Claude's `usage` object: input_tokens is the uncached
// part only, so the cache reads and writes are added to it.
func claudeUsage(raw json.RawMessage) UsageEntry {
	var u struct {
		In        int64 `json:"input_tokens"`
		Out       int64 `json:"output_tokens"`
		CacheRead int64 `json:"cache_read_input_tokens"`
		CacheMake int64 `json:"cache_creation_input_tokens"`
	}
	_ = json.Unmarshal(raw, &u)
	return UsageEntry{Engine: "claude", TokensIn: u.In + u.CacheRead + u.CacheMake, CacheRead: u.CacheRead, CacheWrite: u.CacheMake, TokensOut: u.Out}
}

// claudeSession reads the session id out of `claude -p --output-format json`.
func claudeSession(out []byte) string {
	var raw struct {
		Session string `json:"session_id"`
	}
	_ = json.Unmarshal(bytes.TrimSpace(out), &raw)
	return raw.Session
}

// agentUsage reads a Claude result event's usage.
func agentUsage(event map[string]any) UsageEntry {
	raw, _ := json.Marshal(event["usage"])
	return claudeUsage(raw)
}

// nanoPerCredit is how many of Copilot's nano-AIU make one AI credit.
const nanoPerCredit = 1e9

// copilotUsage reads the calls Copilot CLI wrote down for one session, in
// <home>/session-state/<session>/events.jsonl: one `session.usage_record` per
// model call, with its tokens and the price of each kind, from which its
// credits are worked out. `-p --output-format json` prints none of this, so
// the file is the only place it is. A missing file is no calls.
func copilotUsage(home, session string) []UsageEntry {
	f, err := os.Open(filepath.Join(home, "session-state", session, "events.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []UsageEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.Contains(line, []byte(`"session.usage_record"`)) {
			continue
		}
		var event struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Data      struct {
				Usage struct {
					Model        string `json:"model"`
					Input        int64  `json:"inputTokens"`
					Output       int64  `json:"outputTokens"`
					CacheRead    int64  `json:"cacheReadTokens"`
					CacheWrite   int64  `json:"cacheWriteTokens"`
					Reasoning    int64  `json:"reasoningTokens"`
					Initiator    string `json:"initiator"`
					CopilotUsage struct {
						TokenDetails []struct {
							BatchSize    float64 `json:"batchSize"`
							CostPerBatch float64 `json:"costPerBatch"`
							TokenCount   float64 `json:"tokenCount"`
						} `json:"tokenDetails"`
					} `json:"copilotUsage"`
				} `json:"usage"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &event) != nil || event.Type != "session.usage_record" {
			continue
		}
		u := event.Data.Usage
		var nano float64
		for _, d := range u.CopilotUsage.TokenDetails {
			if d.BatchSize > 0 {
				nano += d.TokenCount * d.CostPerBatch / d.BatchSize
			}
		}
		e := UsageEntry{Engine: "copilot", Model: u.Model, TokensIn: u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite,
			TokensOut: u.Output, Reasoning: u.Reasoning, Credits: nano / nanoPerCredit}
		if u.Initiator == "agent" {
			e.Feature = "on its own"
		}
		if t, err := time.Parse(time.RFC3339Nano, event.Timestamp); err == nil {
			e.At = t.UnixMilli()
		}
		out = append(out, e)
	}
	return out
}

// copilotHome is where Copilot CLI keeps its sessions: $COPILOT_HOME, else ~/.copilot.
func copilotHome() string {
	if home := os.Getenv("COPILOT_HOME"); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".copilot")
}

func (s *Sindri) usage(w http.ResponseWriter, r *http.Request) {
	if s.Usage == nil {
		part.Error(w, http.StatusServiceUnavailable, "the usage ledger is off")
		return
	}
	q := r.URL.Query()
	f := UsageFilter{Since: time.Now().AddDate(0, 0, -7).UnixMilli(), Session: q.Get("session")}
	if v := q.Get("goal"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			part.Error(w, http.StatusBadRequest, "`goal` is a goal id")
			return
		}
		f.GoalID = id
	}
	if v := q.Get("since"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			f.Since = t.UnixMilli()
		} else if t, err := time.ParseInLocation("2006-01-02", v, time.Local); err == nil {
			f.Since = t.UnixMilli()
		} else if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
			f.Since = ms
		} else {
			part.Error(w, http.StatusBadRequest, "`since` is a date (2026-11-01), an RFC 3339 time or milliseconds")
			return
		}
	} else if f.GoalID != 0 || f.Session != "" {
		// A goal or a conversation is shown whole.
		f.Since = 0
	}
	report, err := s.Usage.Report(f)
	if err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	part.JSON(w, http.StatusOK, report)
}

// UsageReportIn is POST /v1/usage: calls a paired device made itself.
type UsageReportIn struct {
	Device  string       `json:"device"`
	Entries []UsageEntry `json:"entries"`
}

// MaxUsageReport is the most entries one POST /v1/usage takes.
const MaxUsageReport = 500

func (s *Sindri) reportUsage(w http.ResponseWriter, r *http.Request) {
	if s.Usage == nil {
		part.Error(w, http.StatusServiceUnavailable, "the usage ledger is off")
		return
	}
	var in UsageReportIn
	if err := part.Decode(r, &in); err != nil || strings.TrimSpace(in.Device) == "" {
		part.Error(w, http.StatusBadRequest, "`device` and `entries` are required")
		return
	}
	if len(in.Entries) > MaxUsageReport {
		part.Error(w, http.StatusBadRequest, "at most "+strconv.Itoa(MaxUsageReport)+" entries at once")
		return
	}
	for _, e := range in.Entries {
		if e.Engine != "claude" && e.Engine != "copilot" || e.Ref == "" {
			part.Error(w, http.StatusBadRequest, "each entry needs `ref` and an `engine` of claude or copilot")
			return
		}
	}
	for _, e := range in.Entries {
		e.Source, e.Device, e.Caller, e.Agent = "device", strings.TrimSpace(in.Device), part.Caller(r), ""
		s.Usage.Record(e)
	}
	part.JSON(w, http.StatusOK, map[string]int{"received": len(in.Entries)})
}
