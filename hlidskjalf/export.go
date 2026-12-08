package hlidskjalf

// The export: every session in full, nested session → prompt → call → tool,
// a page at a time, for `ygg export`. Scrub takes out what could be yours or
// your employer's and keeps the shape and the numbers.

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ExportSession is one session and all it holds.
type ExportSession struct {
	ID         string    `json:"id"`
	Project    string    `json:"project,omitempty"` // named by `ygg export` (ProjectOf)
	Folder     string    `json:"folder,omitempty"`  // Claude Code's folder under ~/.claude/projects
	Cwd        string    `json:"cwd,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	Title      string    `json:"title,omitempty"`
	Version    string    `json:"version,omitempty"`
	Entrypoint string    `json:"entrypoint,omitempty"`
	Caller     string    `json:"caller"`
	GoalID     *int64    `json:"goalId,omitempty"`
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	Scrubbed   bool      `json:"scrubbed"`
	// Prompts, the earliest first. Calls made before any prompt (a resumed
	// session) are under a prompt with no id.
	Prompts []ExportPrompt `json:"prompts"`
}

// ExportPrompt is one prompt you typed and what it led to.
type ExportPrompt struct {
	ID    string       `json:"id"`
	At    time.Time    `json:"at"`
	Text  string       `json:"text"`
	Calls []ExportCall `json:"calls"`
}

// ExportCall is one API call: its tokens, what it wrote and the tools it asked for.
type ExportCall struct {
	ID           string       `json:"id"`
	RequestID    string       `json:"requestId,omitempty"`
	Agent        string       `json:"agent,omitempty"`
	At           time.Time    `json:"at"`
	Model        string       `json:"model"`
	Input        int64        `json:"input"`
	Output       int64        `json:"output"`
	CacheRead    int64        `json:"cacheRead"`
	CacheWrite5m int64        `json:"cacheWrite5m"`
	CacheWrite1h int64        `json:"cacheWrite1h"`
	Thinking     int64        `json:"thinking"`
	WebSearches  int64        `json:"webSearches"`
	WebFetches   int64        `json:"webFetches"`
	ServiceTier  string       `json:"serviceTier,omitempty"`
	Speed        string       `json:"speed,omitempty"`
	StopReason   string       `json:"stopReason,omitempty"`
	Reply        string       `json:"reply"`
	Tools        []ExportTool `json:"tools"`
}

// ExportTool is one tool call.
type ExportTool struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Agent       string     `json:"agent,omitempty"`
	Input       string     `json:"input"`
	Start       time.Time  `json:"start"`
	End         *time.Time `json:"end,omitempty"`
	DurationMs  *int64     `json:"durationMs,omitempty"`
	Error       bool       `json:"error"`
	ErrorText   string     `json:"errorText,omitempty"`
	ResultBytes int64      `json:"resultBytes"`
}

func at(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// Export is up to limit sessions whose id sorts after after, by id, and the
// id to ask after next ("" when there are no more).
func (s *Store) Export(after string, limit int) ([]ExportSession, string, error) {
	rows, err := s.db.Query(`SELECT s.id, s.project, s.cwd, s.branch, s.title, s.version, s.entrypoint, s.first_at, s.last_at,
			CASE WHEN a.caller IS NULL OR a.caller = '' THEN 'you' WHEN a.feature != '' THEN a.caller || ':' || a.feature ELSE a.caller END, a.goal_id
		FROM sessions s LEFT JOIN attributions a ON a.session = s.id WHERE s.id > ? ORDER BY s.id LIMIT ?`, after, limit+1)
	if err != nil {
		return nil, "", err
	}
	var sessions []ExportSession
	for rows.Next() {
		var e ExportSession
		var first, last int64
		var goal sql.NullInt64
		if err := rows.Scan(&e.ID, &e.Folder, &e.Cwd, &e.Branch, &e.Title, &e.Version, &e.Entrypoint, &first, &last, &e.Caller, &goal); err != nil {
			rows.Close()
			return nil, "", err
		}
		e.Start, e.End = at(first), at(last)
		if goal.Valid {
			e.GoalID = &goal.Int64
		}
		sessions = append(sessions, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(sessions) > limit {
		sessions = sessions[:limit]
		next = sessions[limit-1].ID
	}
	for i := range sessions {
		if err := s.fill(&sessions[i]); err != nil {
			return nil, "", err
		}
	}
	return sessions, next, nil
}

// fill reads a session's prompts, calls, replies and tools.
func (s *Store) fill(e *ExportSession) error {
	e.Prompts = []ExportPrompt{}
	index := map[string]int{}
	rows, err := s.db.Query(`SELECT id, at, text FROM prompts WHERE session = ? ORDER BY at, id`, e.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p ExportPrompt
		var ms int64
		if err := rows.Scan(&p.ID, &ms, &p.Text); err != nil {
			rows.Close()
			return err
		}
		p.At, p.Calls = at(ms), []ExportCall{}
		index[p.ID] = len(e.Prompts)
		e.Prompts = append(e.Prompts, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	promptOf := func(id string, ms int64) *ExportPrompt {
		i, ok := index[id]
		if !ok {
			i, ok = index[""]
			if !ok {
				i = len(e.Prompts)
				index[""] = i
				e.Prompts = append(e.Prompts, ExportPrompt{At: at(ms), Calls: []ExportCall{}})
			}
		}
		return &e.Prompts[i]
	}

	rows, err = s.db.Query(`SELECT c.message_id, c.request_id, c.prompt, c.agent, c.at, c.model, c.input, c.output, c.cache_read,
			c.cache_write_5m, c.cache_write_1h, c.thinking, c.web_searches, c.web_fetches, c.service_tier, c.speed, c.stop_reason,
			COALESCE((SELECT group_concat(text, char(10)) FROM (SELECT text FROM replies WHERE message_id = c.message_id ORDER BY at, uuid)), '')
		FROM calls c WHERE c.session = ? ORDER BY c.at, c.message_id`, e.ID)
	if err != nil {
		return err
	}
	type place struct{ prompt, call int }
	calls := map[string]place{}
	var pending []struct {
		prompt string
		call   ExportCall
	}
	for rows.Next() {
		var c ExportCall
		var prompt string
		var ms int64
		if err := rows.Scan(&c.ID, &c.RequestID, &prompt, &c.Agent, &ms, &c.Model, &c.Input, &c.Output, &c.CacheRead,
			&c.CacheWrite5m, &c.CacheWrite1h, &c.Thinking, &c.WebSearches, &c.WebFetches, &c.ServiceTier, &c.Speed, &c.StopReason, &c.Reply); err != nil {
			rows.Close()
			return err
		}
		c.At, c.Tools = at(ms), []ExportTool{}
		pending = append(pending, struct {
			prompt string
			call   ExportCall
		}{prompt, c})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range pending {
		target := promptOf(p.prompt, p.call.At.UnixMilli())
		calls[p.call.ID] = place{index[target.ID], len(target.Calls)}
		target.Calls = append(target.Calls, p.call)
	}

	rows, err = s.db.Query(`SELECT id, message_id, prompt, agent, name, input, started_at, ended_at, duration_ms, error, error_text, result_bytes
		FROM tools WHERE session = ? ORDER BY started_at, id`, e.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t ExportTool
		var message, prompt string
		var start int64
		var end, duration sql.NullInt64
		var failed int
		if err := rows.Scan(&t.ID, &message, &prompt, &t.Agent, &t.Name, &t.Input, &start, &end, &duration, &failed, &t.ErrorText, &t.ResultBytes); err != nil {
			return err
		}
		t.Start, t.Error = at(start), failed == 1
		if end.Valid {
			ended := at(end.Int64)
			t.End = &ended
		}
		if duration.Valid {
			t.DurationMs = &duration.Int64
		}
		where, ok := calls[message]
		if !ok {
			// A call that was never counted (Claude Code's own): one of its own.
			target := promptOf(prompt, start)
			where = place{index[target.ID], len(target.Calls)}
			target.Calls = append(target.Calls, ExportCall{ID: message, At: t.Start, Agent: t.Agent, Tools: []ExportTool{}})
			calls[message] = where
		}
		call := &e.Prompts[where.prompt].Calls[where.call]
		call.Tools = append(call.Tools, t)
	}
	sort.SliceStable(e.Prompts, func(i, j int) bool { return e.Prompts[i].At.Before(e.Prompts[j].At) })
	return rows.Err()
}

// ProjectOf names a session's project for the export: an agent's worktree
// (<root>/.agent-worktrees/<repo>/<branch>) counts as its repo, a folder
// under one of roots as that folder's first part, anything else as its own
// last part. Without a cwd it is Claude Code's folder name.
func ProjectOf(cwd, folder string, roots []string) string {
	if cwd == "" {
		return folder
	}
	clean := filepath.Clean(cwd)
	if _, rest, ok := strings.Cut(clean, string(filepath.Separator)+".agent-worktrees"+string(filepath.Separator)); ok {
		repo, _, _ := strings.Cut(rest, string(filepath.Separator))
		return repo
	}
	for _, root := range roots {
		if rel, err := filepath.Rel(filepath.Clean(root), clean); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			first, _, _ := strings.Cut(rel, string(filepath.Separator))
			return first
		}
	}
	return filepath.Base(clean)
}

// Aliases hands out stable stand-ins: the same name gets the same alias
// across the whole export.
type Aliases struct {
	kinds map[string]map[string]string
}

// For is name's alias of a kind: "project-1", "server-2".
func (a *Aliases) For(kind, name string) string {
	if a.kinds == nil {
		a.kinds = map[string]map[string]string{}
	}
	names := a.kinds[kind]
	if names == nil {
		names = map[string]string{}
		a.kinds[kind] = names
	}
	alias, ok := names[name]
	if !ok {
		alias = fmt.Sprintf("%s-%d", kind, len(names)+1)
		names[name] = alias
	}
	return alias
}

// Scrub takes out of e all that could be yours or your employer's: every
// text (prompts, replies, tool inputs, errors, the title), the paths and the
// branch, and the names of MCP servers and their tools; the project becomes
// an alias. What is kept is the shape and the numbers: times, models,
// tokens, built-in tool names, durations, failures and result sizes.
func Scrub(e *ExportSession, aliases *Aliases) {
	e.Project = aliases.For("project", e.Project)
	e.Folder, e.Cwd, e.Branch, e.Title = "", "", "", ""
	e.Scrubbed = true
	for i := range e.Prompts {
		p := &e.Prompts[i]
		p.Text = ""
		for j := range p.Calls {
			c := &p.Calls[j]
			c.Reply = ""
			for k := range c.Tools {
				t := &c.Tools[k]
				t.Input, t.ErrorText = "", ""
				t.Name = scrubTool(t.Name, aliases)
			}
		}
	}
}

// scrubTool keeps a built-in tool's name; an MCP tool's server and tool
// become aliases: mcp__server-1__tool-3.
func scrubTool(name string, aliases *Aliases) string {
	rest, ok := strings.CutPrefix(name, "mcp__")
	if !ok {
		return name
	}
	server, tool, found := strings.Cut(rest, "__")
	if !found {
		return "mcp__" + aliases.For("server", rest)
	}
	return "mcp__" + aliases.For("server", server) + "__" + aliases.For("tool", server+"__"+tool)
}
