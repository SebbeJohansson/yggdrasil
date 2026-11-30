package hlidskjalf

// The plan's limits, as Claude Code's status line is given them: the share of
// the 5-hour and 7-day windows used on Pro and Max, and the spend limit behind
// a Claude apps gateway. `ygg statusline` posts them here.

import "database/sql"

// Window is one limit: how much of it is used and when it resets.
type Window struct {
	UsedPercent float64 `json:"usedPercent"`
	// ResetsAt is when the window resets, in Unix seconds.
	ResetsAt int64   `json:"resetsAt,omitempty"`
	UsedUSD  float64 `json:"usedUsd,omitempty"`
	LimitUSD float64 `json:"limitUsd,omitempty"`
	Period   string  `json:"period,omitempty"`
}

// Plan is the last shares the status line saw. A window that has reset since
// is left out: its share is no longer known.
type Plan struct {
	Known    bool    `json:"known"`
	At       int64   `json:"at,omitempty"`
	Model    string  `json:"model,omitempty"`
	FiveHour *Window `json:"fiveHour,omitempty"`
	SevenDay *Window `json:"sevenDay,omitempty"`
	Spend    *Window `json:"spend,omitempty"`
}

// StatusLimits is the `rate_limits` Claude Code gives its status line.
type StatusLimits struct {
	FiveHour *statusWindow `json:"five_hour"`
	SevenDay *statusWindow `json:"seven_day"`
	Spend    *statusWindow `json:"spend_limit"`
}

type statusWindow struct {
	UsedPercent *float64 `json:"used_percentage"`
	ResetsAt    *int64   `json:"resets_at"`
	UsedUSD     *float64 `json:"used_usd"`
	LimitUSD    *float64 `json:"limit_usd"`
	Period      *string  `json:"period"`
}

// StatusInput is the part of the status line's input POST /v1/plan takes.
type StatusInput struct {
	SessionID string `json:"session_id"`
	Model     struct {
		ID string `json:"id"`
	} `json:"model"`
	RateLimits *StatusLimits `json:"rate_limits"`
}

func pct(w *statusWindow) (any, any) {
	if w == nil || w.UsedPercent == nil {
		return nil, nil
	}
	var resets any
	if w.ResetsAt != nil {
		resets = *w.ResetsAt
	}
	return *w.UsedPercent, resets
}

func ptr[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// RecordPlan stores the shares when they differ from the last stored; it
// reports whether it stored them.
func (s *Store) RecordPlan(in StatusInput) (bool, error) {
	l := in.RateLimits
	if l == nil {
		return false, nil
	}
	fh, fhr := pct(l.FiveHour)
	sd, sdr := pct(l.SevenDay)
	sp, spr := pct(l.Spend)
	var used, limit, period any
	if l.Spend != nil {
		used, limit, period = ptr(l.Spend.UsedUSD), ptr(l.Spend.LimitUSD), ptr(l.Spend.Period)
	}
	if fh == nil && sd == nil && sp == nil {
		return false, nil
	}
	var same int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM (SELECT * FROM plan ORDER BY id DESC LIMIT 1) WHERE
		five_hour IS ? AND five_hour_resets IS ? AND seven_day IS ? AND seven_day_resets IS ? AND spend IS ? AND spend_resets IS ?
		AND spend_used_usd IS ? AND spend_limit_usd IS ? AND spend_period IS ?`,
		fh, fhr, sd, sdr, sp, spr, used, limit, period).Scan(&same)
	if same > 0 {
		return false, nil
	}
	_, err := s.db.Exec(`INSERT INTO plan (at, session, model, five_hour, five_hour_resets, seven_day, seven_day_resets, spend, spend_resets,
		spend_used_usd, spend_limit_usd, spend_period) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.ms(), in.SessionID, in.Model.ID, fh, fhr, sd, sdr, sp, spr, used, limit, period)
	return err == nil, err
}

// Plan is the last shares stored, without the windows that have reset.
func (s *Store) Plan() (Plan, error) {
	var p Plan
	var fh, sd, sp, used, limit sql.NullFloat64
	var fhr, sdr, spr sql.NullInt64
	var period sql.NullString
	err := s.db.QueryRow(`SELECT at, model, five_hour, five_hour_resets, seven_day, seven_day_resets, spend, spend_resets,
		spend_used_usd, spend_limit_usd, spend_period FROM plan ORDER BY id DESC LIMIT 1`).
		Scan(&p.At, &p.Model, &fh, &fhr, &sd, &sdr, &sp, &spr, &used, &limit, &period)
	if err == sql.ErrNoRows {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	now := s.now().Unix()
	window := func(share sql.NullFloat64, resets sql.NullInt64) *Window {
		if !share.Valid || resets.Valid && resets.Int64 <= now {
			return nil
		}
		return &Window{UsedPercent: share.Float64, ResetsAt: resets.Int64}
	}
	p.FiveHour, p.SevenDay, p.Spend = window(fh, fhr), window(sd, sdr), window(sp, spr)
	if p.Spend != nil {
		p.Spend.UsedUSD, p.Spend.LimitUSD, p.Spend.Period = used.Float64, limit.Float64, period.String
	}
	p.Known = p.FiveHour != nil || p.SevenDay != nil || p.Spend != nil
	return p, nil
}

// Highest is the plan's most used window and its name ("5-hour", "7-day",
// "spend"); nil when none is known.
func (p Plan) Highest() (string, *Window) {
	var name string
	var top *Window
	for _, w := range []struct {
		name string
		w    *Window
	}{{"5-hour", p.FiveHour}, {"7-day", p.SevenDay}, {"spend", p.Spend}} {
		if w.w != nil && (top == nil || w.w.UsedPercent > top.UsedPercent) {
			name, top = w.name, w.w
		}
	}
	return name, top
}

// Attribution says who asked for a session's calls: Sindri for its agents
// ("agent", with the goal) and for /v1/complete (the part that asked, and
// what for). A session nobody claims is yours.
type Attribution struct {
	Session string `json:"session"`
	Caller  string `json:"caller,omitempty"`
	Feature string `json:"feature,omitempty"`
	Agent   string `json:"agent,omitempty"`
	GoalID  int64  `json:"goalId,omitempty"`
}

// Attribute stores who asked for a session; a later one replaces it.
func (s *Store) Attribute(a Attribution) error {
	var goal any
	if a.GoalID != 0 {
		goal = a.GoalID
	}
	_, err := s.db.Exec(`INSERT INTO attributions (session, at, caller, feature, agent, goal_id) VALUES (?,?,?,?,?,?)
		ON CONFLICT(session) DO UPDATE SET at = excluded.at, caller = excluded.caller, feature = excluded.feature,
			agent = excluded.agent, goal_id = COALESCE(excluded.goal_id, goal_id)`,
		a.Session, s.ms(), a.Caller, a.Feature, a.Agent, goal)
	return err
}
