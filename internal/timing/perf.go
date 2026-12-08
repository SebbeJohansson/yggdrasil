package timing

// Each part's performance: its steps, grouped by name, over a window back
// from now (GET /v1/perf).

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Samples is every step since a time (epoch ms), for Summarize.
func (r *Recorder) Samples(ctx context.Context, since int64) ([]Sample, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT step, ms, ok, cost FROM steps WHERE start >= ?`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	samples := []Sample{}
	for rows.Next() {
		var s Sample
		if err := rows.Scan(&s.Name, &s.MS, &s.OK, &s.CostUSD); err != nil {
			return nil, err
		}
		samples = append(samples, s)
	}
	return samples, rows.Err()
}

// Sample is one timed thing, for Summarize.
type Sample struct {
	Name    string
	Detail  string
	MS      int64
	OK      bool
	CostUSD *float64
	Tokens  *int
}

// Stat is how one kind of step or model call did.
type Stat struct {
	// Kind is step (a part's own steps) or model (its model calls, by purpose).
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Detail is what the rows were on, e.g. a model call's models.
	Detail  *string  `json:"detail"`
	Count   int      `json:"count"`
	Errors  int      `json:"errors"`
	P50MS   int64    `json:"p50Ms"`
	P95MS   int64    `json:"p95Ms"`
	CostUSD *float64 `json:"costUsd"`
	Tokens  *int     `json:"tokens"`
}

// Perf is GET /v1/perf's answer.
type Perf struct {
	Part  string `json:"part"`
	Since int64  `json:"since"`
	Stats []Stat `json:"stats"`
}

// Percentile is the p-th percentile (0-100) of sorted values, nearest rank.
func Percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

// Summarize groups samples by name: count, errors, p50 and p95 of the ones
// that went fine (all of them when none did), cost and tokens.
func Summarize(kind string, samples []Sample) []Stat {
	groups := map[string][]Sample{}
	for _, s := range samples {
		groups[s.Name] = append(groups[s.Name], s)
	}
	stats := []Stat{}
	for name, group := range groups {
		stat := Stat{Kind: kind, Name: name, Count: len(group)}
		var fine, all []int64
		var details []string
		for _, s := range group {
			all = append(all, s.MS)
			if s.OK {
				fine = append(fine, s.MS)
			} else {
				stat.Errors++
			}
			if s.CostUSD != nil {
				cost := *s.CostUSD
				if stat.CostUSD != nil {
					cost += *stat.CostUSD
				}
				stat.CostUSD = &cost
			}
			if s.Tokens != nil {
				tokens := *s.Tokens
				if stat.Tokens != nil {
					tokens += *stat.Tokens
				}
				stat.Tokens = &tokens
			}
			if s.Detail != "" && !slices.Contains(details, s.Detail) {
				details = append(details, s.Detail)
			}
		}
		if len(fine) == 0 {
			fine = all
		}
		slices.Sort(fine)
		stat.P50MS, stat.P95MS = Percentile(fine, 50), Percentile(fine, 95)
		if len(details) > 0 {
			slices.Sort(details)
			detail := strings.Join(details, ", ")
			stat.Detail = &detail
		}
		stats = append(stats, stat)
	}
	sort.Slice(stats, func(i, j int) bool { return stats[i].Name < stats[j].Name })
	return stats
}

// Since reads ?since= as a window back from now: 24h (the default), 7d, or
// any number of h or d up to Keep. It is the window's start in epoch ms.
func Since(r *http.Request, now time.Time) (int64, error) {
	text := r.URL.Query().Get("since")
	if text == "" {
		text = "24h"
	}
	unit := map[byte]time.Duration{'h': time.Hour, 'd': 24 * time.Hour}[text[len(text)-1]]
	n, err := strconv.Atoi(text[:len(text)-1])
	if unit == 0 || err != nil || n < 1 || time.Duration(n)*unit > Keep {
		return 0, fmt.Errorf("`since` must be a number of hours or days up to 30d, e.g. 24h or 7d")
	}
	return now.Add(-time.Duration(n) * unit).UnixMilli(), nil
}
