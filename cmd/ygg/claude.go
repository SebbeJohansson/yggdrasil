package main

// All of your Claude Code use, from Hliðskjálf: `ygg claude`, `ygg traces`,
// `ygg tools`, and
// what Claude Code runs: `ygg statusline` (its status line) and `ygg ingest`
// (its Stop, SubagentStop and SessionEnd hooks). See README, Hliðskjálf.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"yggdrasil/hlidskjalf"
	"yggdrasil/internal/call"
	"yggdrasil/internal/where"
)

// usagePart is the part that holds Claude usage.
const usagePart = hlidskjalf.Name

func sinceQuery(path, since string, more ...string) string {
	values := url.Values{}
	if since != "" {
		values.Set("since", since)
	}
	for i := 0; i+1 < len(more); i += 2 {
		if more[i+1] != "" {
			values.Set(more[i], more[i+1])
		}
	}
	if len(values) == 0 {
		return path
	}
	return path + "?" + values.Encode()
}

// tokens says a count short: 950, 12.3k, 4.5M.
func tokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

func resetsIn(unix int64) string {
	if unix == 0 {
		return ""
	}
	left := time.Unix(unix, 0).Sub(now())
	if left <= 0 {
		return ""
	}
	if left < 48*time.Hour {
		left = left.Round(time.Minute)
		if left < time.Hour {
			return fmt.Sprintf(", resets in %dm", int(left.Minutes()))
		}
		return fmt.Sprintf(", resets in %dh%02dm", int(left.Hours()), int(left.Minutes())%60)
	}
	return ", resets " + time.Unix(unix, 0).Local().Format("Mon 15:04")
}

func planLines(plan hlidskjalf.Plan) {
	if !plan.Known {
		fmt.Fprintln(out, "  plan: not known yet (set the status line to `ygg statusline`; Pro and Max only)")
		return
	}
	for _, w := range []struct {
		name string
		w    *hlidskjalf.Window
	}{{"5-hour", plan.FiveHour}, {"7-day", plan.SevenDay}, {"spend", plan.Spend}} {
		if w.w == nil {
			continue
		}
		extra := ""
		if w.w.LimitUSD > 0 {
			extra = fmt.Sprintf(" ($%.2f of $%.2f %s)", w.w.UsedUSD, w.w.LimitUSD, w.w.Period)
		}
		fmt.Fprintf(out, "  plan %-7s %3.0f%% used%s%s\n", w.name, w.w.UsedPercent, extra, resetsIn(w.w.ResetsAt))
	}
}

// claudeCommand prints Hliðskjálf's totals. `ygg usage` is Sindri's ledger:
// its agents and answers, Claude and Copilot alike.
func claudeCommand(args []string) int {
	set := flag.NewFlagSet("claude", flag.ContinueOnError)
	asJSON := set.Bool("json", false, "print what Hliðskjálf answered")
	since := set.String("since", "", "a date or RFC 3339 time (default 7 days ago)")
	if _, err := flags(set, args); err != nil {
		return failed("claude", err)
	}
	var report hlidskjalf.UsageReport
	if err := read(usagePart, sinceQuery("/v1/usage", *since), &report); err != nil {
		return failed("claude", err)
	}
	if *asJSON {
		return printJSON(report)
	}
	line := func(t hlidskjalf.Totals, key string) {
		prompt := t.Input + t.CacheRead + t.CacheWrite
		cached := 0.0
		if prompt > 0 {
			cached = float64(t.CacheRead) / float64(prompt) * 100
		}
		fmt.Fprintf(out, "  %-40s %6d calls  %7s in (%2.0f%% cached)  %7s out\n", clipKey(key), t.Calls, tokens(prompt), cached, tokens(t.Output))
	}
	fmt.Fprintln(out, "Claude Code use")
	line(report.Total, "total")
	planLines(report.Plan)
	for _, group := range []struct {
		title string
		rows  []hlidskjalf.Totals
		most  int
	}{{"By day", report.ByDay, 14}, {"By model", report.ByModel, 10}, {"By project", report.ByProject, 10}, {"By caller", report.ByCaller, 10}, {"By goal", report.ByGoal, 10}} {
		if group.title == "By goal" && len(group.rows) == 1 && group.rows[0].Key == "" {
			continue
		}
		fmt.Fprintln(out, group.title)
		if len(group.rows) == 0 {
			fmt.Fprintln(out, "  nothing yet")
		}
		for i, row := range group.rows {
			if i == group.most {
				fmt.Fprintf(out, "  … and %d more (--json)\n", len(group.rows)-i)
				break
			}
			key := row.Key
			switch {
			case group.title == "By goal" && key == "":
				key = "no goal"
			case group.title == "By goal":
				key = "goal " + key
			case group.title == "By project":
				key = shortPath(key)
			}
			line(row, key)
		}
	}
	return 0
}

func shortPath(path string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rest, ok := strings.CutPrefix(path, home); ok {
			return "~" + rest
		}
	}
	return path
}

func clipKey(key string) string {
	if len([]rune(key)) <= 40 {
		return key
	}
	r := []rune(key)
	return "…" + string(r[len(r)-39:])
}

func oneLine(text string, keep int) string {
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > keep {
		return string(r[:keep-1]) + "…"
	}
	return text
}

// traces lists the latest prompts, or prints one with its spans.
func traces(args []string) int {
	set := flag.NewFlagSet("traces", flag.ContinueOnError)
	asJSON := set.Bool("json", false, "print what Hliðskjálf answered")
	since := set.String("since", "", "a date or RFC 3339 time (default 1 day ago)")
	limit := set.String("limit", "20", "how many prompts")
	words, err := flags(set, args)
	if err != nil {
		return failed("traces", err)
	}
	if len(words) > 0 {
		var trace hlidskjalf.Trace
		if err := read(usagePart, "/v1/traces/"+url.PathEscape(words[0]), &trace); err != nil {
			return failed("traces", err)
		}
		if *asJSON {
			return printJSON(trace)
		}
		fmt.Fprintf(out, "%s  %s\n", time.UnixMilli(trace.At).Local().Format("2006-01-02 15:04:05"), oneLine(trace.Text, 100))
		fmt.Fprintf(out, "  %s in %s, %s; %d calls, %d tools (%d failed), %s in, %s out\n", trace.Session, shortPath(trace.Project), trace.Caller,
			trace.Calls, trace.Tools, trace.ToolErrors, tokens(trace.Input+trace.CacheRead+trace.CacheWrite), tokens(trace.Output))
		for _, sp := range trace.Spans {
			at := time.UnixMilli(sp.At).Sub(time.UnixMilli(trace.At)).Round(100 * time.Millisecond)
			who := ""
			if sp.Agent != "" {
				who = " [" + sp.Agent[:min(8, len(sp.Agent))] + "]"
			}
			if sp.Kind == "call" {
				fmt.Fprintf(out, "  +%-8s call %s%s  %s in, %s out%s\n", at, sp.Model, who, tokens(sp.Input+sp.CacheRead+sp.CacheWrite), tokens(sp.Output), stop(sp.StopReason))
				if sp.Reply != "" {
					fmt.Fprintf(out, "             > %s\n", oneLine(sp.Reply, 90))
				}
				continue
			}
			state := "ok"
			if sp.Error {
				state = "FAILED: " + oneLine(sp.ErrorText, 60)
			}
			fmt.Fprintf(out, "  +%-8s   %s%s %s  %s  %s\n", at, sp.Name, who, time.Duration(sp.DurationMs)*time.Millisecond, oneLine(sp.ToolInput, 50), state)
		}
		return 0
	}
	var list struct {
		Traces []hlidskjalf.Trace `json:"traces"`
	}
	if err := read(usagePart, sinceQuery("/v1/traces", *since, "limit", *limit), &list); err != nil {
		return failed("traces", err)
	}
	if *asJSON {
		return printJSON(list)
	}
	if len(list.Traces) == 0 {
		fmt.Fprintln(out, "No prompts since then.")
	}
	for _, t := range list.Traces {
		failedTools := ""
		if t.ToolErrors > 0 {
			failedTools = fmt.Sprintf(" (%d failed)", t.ToolErrors)
		}
		fmt.Fprintf(out, "%s  %-6s %3d calls %4d tools%s  %7s out  %s\n    %s\n", time.UnixMilli(t.At).Local().Format("01-02 15:04"),
			(time.Duration(t.EndAt-t.At) * time.Millisecond).Round(time.Second), t.Calls, t.Tools, failedTools, tokens(t.Output), oneLine(t.Text, 70), t.Prompt)
	}
	return 0
}

func stop(reason string) string {
	if reason == "" || reason == "tool_use" || reason == "end_turn" {
		return ""
	}
	return " (" + reason + ")"
}

// toolsCommand prints each tool's calls.
func toolsCommand(args []string) int {
	set := flag.NewFlagSet("tools", flag.ContinueOnError)
	asJSON := set.Bool("json", false, "print what Hliðskjálf answered")
	since := set.String("since", "", "a date or RFC 3339 time (default 7 days ago)")
	if _, err := flags(set, args); err != nil {
		return failed("tools", err)
	}
	var list struct {
		Tools []hlidskjalf.ToolTotals `json:"tools"`
	}
	if err := read(usagePart, sinceQuery("/v1/tools", *since), &list); err != nil {
		return failed("tools", err)
	}
	if *asJSON {
		return printJSON(list)
	}
	if len(list.Tools) == 0 {
		fmt.Fprintln(out, "No tool calls since then.")
	}
	for _, t := range list.Tools {
		fmt.Fprintf(out, "  %-40s %6d calls  %4d failed  avg %-7s max %s\n", clipTool(t.Name), t.Calls, t.Errors,
			(time.Duration(t.AvgMs) * time.Millisecond).Round(100*time.Millisecond), (time.Duration(t.MaxMs) * time.Millisecond).Round(time.Second))
	}
	return 0
}

func clipTool(name string) string {
	if len(name) <= 40 {
		return name
	}
	return name[:39] + "…"
}

// statusInput is what Claude Code gives its status line that `ygg statusline` shows.
type statusInput struct {
	hlidskjalf.StatusInput
	Model struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	} `json:"model"`
	ContextWindow struct {
		UsedPercentage *float64 `json:"used_percentage"`
	} `json:"context_window"`
}

// statusline is Claude Code's status line: it prints the model, the context
// used and the plan's shares, and hands the shares to Hliðskjálf. It never
// fails: a status line that errors shows nothing.
func statusline(stdin io.Reader, poster func(hlidskjalf.StatusInput)) int {
	data, _ := io.ReadAll(io.LimitReader(stdin, 1<<20))
	var in statusInput
	if json.Unmarshal(data, &in) != nil {
		return 0
	}
	in.StatusInput.Model.ID = in.Model.ID
	if in.RateLimits != nil && poster != nil {
		poster(in.StatusInput)
	}
	parts := []string{}
	if in.Model.DisplayName != "" {
		parts = append(parts, in.Model.DisplayName)
	}
	if c := in.ContextWindow.UsedPercentage; c != nil {
		parts = append(parts, fmt.Sprintf("ctx %.0f%%", *c))
	}
	if l := in.RateLimits; l != nil {
		for _, w := range []struct {
			name string
			w    any
		}{{"5h", l.FiveHour}, {"7d", l.SevenDay}, {"spend", l.Spend}} {
			if share := sharePercent(w.w); share != "" {
				parts = append(parts, w.name+" "+share)
			}
		}
	}
	fmt.Fprintln(out, strings.Join(parts, " · "))
	return 0
}

// sharePercent reads used_percentage out of a status window, through JSON so
// the window's type can stay Hliðskjálf's own.
func sharePercent(w any) string {
	data, _ := json.Marshal(w)
	var window struct {
		UsedPercentage *float64 `json:"used_percentage"`
	}
	if json.Unmarshal(data, &window) != nil || window.UsedPercentage == nil {
		return ""
	}
	return fmt.Sprintf("%.0f%%", *window.UsedPercentage)
}

// quickPart is Hliðskjálf with a short timeout: Claude Code waits for these.
func quickPart() *call.Part {
	return call.New(usagePart, where.URL(usagePart), ownerToken(), 1500*time.Millisecond)
}

func postPlan(in hlidskjalf.StatusInput) {
	_ = quickPart().Do(context.Background(), "POST", "/v1/plan", in, nil)
}

// ingest asks Hliðskjálf to read the transcripts now. A hook that fails
// shows an error in Claude Code, so this never fails.
func ingest() int {
	_, _ = io.Copy(io.Discard, io.LimitReader(os.Stdin, 1<<20))
	_ = quickPart().Do(context.Background(), "POST", "/v1/ingest", nil, nil)
	return 0
}
