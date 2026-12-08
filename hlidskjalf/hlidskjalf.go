// Package hlidskjalf is Hliðskjálf, Odin's high seat: it sees all of your
// Claude Code use. It reads every transcript under ~/.claude/projects into a
// database (sessions, prompts, each API call's tokens, each tool call), keeps
// the plan's limits the status line is given, and answers usage, traces and
// tool totals. When a window of the plan passes AlertAt percent it raises
// `claude-usage` on Gjallar. Transcripts Claude Code cleans up stay here.
package hlidskjalf

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"yggdrasil/internal/alert"
	"yggdrasil/internal/part"
)

// Name is the part's name.
const Name = "hlidskjalf"

// AlertKey is the alert raised when the plan runs low.
const AlertKey = "claude-usage"

// Hlidskjalf is the part.
type Hlidskjalf struct {
	Store *Store
	// Projects is Claude Code's transcripts folder.
	Projects string
	// Gjallar gets the alert; a zero client is off.
	Gjallar *alert.Client
	// AlertAt is the share of a window, in percent, that raises the alert; 0 is off.
	AlertAt float64
	// Complete asks Haiku for a session's learnings; nil is off.
	Complete CompleteFunc
	// LearnBatch is how many sessions one learning run reads.
	LearnBatch int
	// Roots are where your projects are, to name a session's project.
	Roots []string
	Zone  *time.Location
	Logf  func(string, ...any)

	ingesting sync.Mutex
	pending   sync.WaitGroup
	alertMu   sync.Mutex
	raised    *bool
}

// New makes the part.
func New(store *Store, projects string, gjallar *alert.Client) *Hlidskjalf {
	return &Hlidskjalf{Store: store, Projects: projects, Gjallar: gjallar, AlertAt: 80, LearnBatch: 3, Zone: time.Local}
}

func (h *Hlidskjalf) logf(format string, args ...any) {
	if h.Logf != nil {
		h.Logf(format, args...)
	}
}

// Ingest reads what is new in the transcripts. Runs never overlap.
func (h *Hlidskjalf) Ingest() (int, error) {
	h.ingesting.Lock()
	defer h.ingesting.Unlock()
	return h.Store.Ingest(h.Projects)
}

// Wait waits for ingests started by POST /v1/ingest.
func (h *Hlidskjalf) Wait() { h.pending.Wait() }

// Mount adds the routes and the loops.
func (h *Hlidskjalf) Mount(p *part.Part, every time.Duration) {
	p.Handle("GET /v1/usage", h.getUsage)
	p.Handle("GET /v1/tools", h.getTools)
	p.Handle("GET /v1/traces", h.getTraces)
	p.Handle("GET /v1/traces/{prompt}", h.getTrace)
	p.Handle("GET /v1/export", h.getExport)
	p.Handle("GET /v1/graph", h.getGraph)
	p.Handle("GET /v1/plan", h.getPlan)
	p.Handle("POST /v1/plan", h.postPlan)
	p.Handle("POST /v1/ingest", h.postIngest)
	p.Handle("POST /v1/attribute", h.postAttribute)
	p.Loop("ingest", every, func(context.Context) error {
		_, err := h.Ingest()
		return err
	})
	p.Loop("plan", time.Minute, func(ctx context.Context) error {
		return h.CheckPlan(ctx)
	})
	if h.Complete != nil {
		p.Loop("learn", time.Minute, func(ctx context.Context) error {
			_, err := h.Learn(ctx, h.LearnBatch)
			return err
		})
	}
}

// since reads `since`: a date, an RFC 3339 time or milliseconds; fallback when empty.
func since(r *http.Request, fallback time.Time, zone *time.Location) (int64, error) {
	v := r.URL.Query().Get("since")
	if v == "" {
		return fallback.UnixMilli(), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UnixMilli(), nil
	}
	if t, err := time.ParseInLocation("2006-01-02", v, zone); err == nil {
		return t.UnixMilli(), nil
	}
	if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
		return ms, nil
	}
	return 0, fmt.Errorf("`since` is a date (2026-11-01), an RFC 3339 time or milliseconds")
}

func (h *Hlidskjalf) zone() *time.Location {
	if h.Zone == nil {
		return time.Local
	}
	return h.Zone
}

func (h *Hlidskjalf) getUsage(w http.ResponseWriter, r *http.Request) {
	from, err := since(r, h.Store.now().AddDate(0, 0, -7), h.zone())
	if err != nil {
		part.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	report, err := h.Store.Usage(from, h.zone())
	if err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	part.JSON(w, http.StatusOK, report)
}

func (h *Hlidskjalf) getTools(w http.ResponseWriter, r *http.Request) {
	from, err := since(r, h.Store.now().AddDate(0, 0, -7), h.zone())
	if err != nil {
		part.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	tools, err := h.Store.Tools(from)
	if err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	part.JSON(w, http.StatusOK, map[string]any{"since": from, "tools": tools})
}

func (h *Hlidskjalf) getTraces(w http.ResponseWriter, r *http.Request) {
	from, err := since(r, h.Store.now().AddDate(0, 0, -1), h.zone())
	if err != nil {
		part.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 500 {
			part.Error(w, http.StatusBadRequest, "`limit` is 1 to 500")
			return
		}
	}
	traces, err := h.Store.Traces(from, limit, 200, r.URL.Query().Get("session"))
	if err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	part.JSON(w, http.StatusOK, map[string]any{"since": from, "traces": traces})
}

func (h *Hlidskjalf) getTrace(w http.ResponseWriter, r *http.Request) {
	trace, found, err := h.Store.Trace(r.PathValue("prompt"))
	if err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		part.Error(w, http.StatusNotFound, "no such prompt")
		return
	}
	part.JSON(w, http.StatusOK, trace)
}

// getExport is for you alone: it holds every prompt, reply and tool input.
func (h *Hlidskjalf) getExport(w http.ResponseWriter, r *http.Request) {
	if part.Caller(r) != part.Owner {
		part.Error(w, http.StatusForbidden, "only the owner may export")
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		var err error
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 500 {
			part.Error(w, http.StatusBadRequest, "`limit` is 1 to 500")
			return
		}
	}
	sessions, next, err := h.Store.Export(r.URL.Query().Get("after"), limit)
	if err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sessions == nil {
		sessions = []ExportSession{}
	}
	part.JSON(w, http.StatusOK, map[string]any{"sessions": sessions, "next": next})
}

func (h *Hlidskjalf) getGraph(w http.ResponseWriter, r *http.Request) {
	graph, err := h.Store.Graph(r.URL.Query().Get("project"), h.Roots, h.Projects)
	if err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	graph.Learning.On = h.Complete != nil
	part.JSON(w, http.StatusOK, graph)
}

func (h *Hlidskjalf) getPlan(w http.ResponseWriter, _ *http.Request) {
	plan, err := h.Store.Plan()
	if err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	part.JSON(w, http.StatusOK, plan)
}

func (h *Hlidskjalf) postPlan(w http.ResponseWriter, r *http.Request) {
	var in StatusInput
	if err := part.Decode(r, &in); err != nil {
		part.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	stored, err := h.Store.RecordPlan(in)
	if err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	if stored {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = h.CheckPlan(ctx)
		}()
	}
	part.JSON(w, http.StatusOK, map[string]bool{"stored": stored})
}

func (h *Hlidskjalf) postIngest(w http.ResponseWriter, _ *http.Request) {
	h.pending.Add(1)
	go func() {
		defer h.pending.Done()
		if _, err := h.Ingest(); err != nil {
			h.logf("ingest: %v", err)
		}
	}()
	part.JSON(w, http.StatusAccepted, map[string]bool{"started": true})
}

func (h *Hlidskjalf) postAttribute(w http.ResponseWriter, r *http.Request) {
	var a Attribution
	if err := part.Decode(r, &a); err != nil {
		part.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if a.Session == "" {
		part.Error(w, http.StatusBadRequest, "`session` is the Claude Code session id")
		return
	}
	if a.Caller == "" {
		a.Caller = part.Caller(r)
	}
	if err := h.Store.Attribute(a); err != nil {
		part.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	part.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// CheckPlan raises the alert when a window of the plan is at AlertAt percent
// or more, and resolves it when none is.
func (h *Hlidskjalf) CheckPlan(ctx context.Context) error {
	if h.AlertAt <= 0 || h.Gjallar == nil {
		return nil
	}
	h.alertMu.Lock()
	defer h.alertMu.Unlock()
	plan, err := h.Store.Plan()
	if err != nil {
		return err
	}
	name, top := plan.Highest()
	if top != nil && top.UsedPercent >= h.AlertAt {
		detail := fmt.Sprintf("%.0f%% of the %s limit is used", top.UsedPercent, name)
		if top.ResetsAt > 0 {
			detail += "; it resets at " + time.Unix(top.ResetsAt, 0).In(h.zone()).Format("Mon 15:04")
		}
		err := h.Gjallar.Raise(ctx, alert.Raise{Key: AlertKey, Severity: alert.Warning,
			Title:  fmt.Sprintf("Claude's %s limit is at %.0f%%", name, top.UsedPercent),
			Detail: detail + ". See ygg claude."})
		if err == nil || errors.Is(err, alert.ErrOff) {
			raised := true
			h.raised = &raised
		}
		if errors.Is(err, alert.ErrOff) {
			return nil
		}
		return err
	}
	// Unknown after a restart: resolve once in case an alert was left open.
	if h.raised == nil || *h.raised {
		err := h.Gjallar.Resolve(ctx, AlertKey)
		if err == nil || errors.Is(err, alert.ErrOff) {
			raised := false
			h.raised = &raised
			return nil
		}
		return err
	}
	return nil
}
