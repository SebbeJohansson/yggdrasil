package hlidskjalf

// Reading Claude Code's transcripts: ~/.claude/projects/<project>/<session>.jsonl,
// and each session's subagents in <session>/subagents/agent-<id>.jsonl. Each
// file is read from the byte the last run stopped at, so a run reads only
// what is new. A line still being written (no newline yet) waits for the
// next run.

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Clips: how much of a prompt, a reply's text block, a tool's input and a
// tool's error is kept.
const (
	PromptKeep = 20000
	ReplyKeep  = 20000
	InputKeep  = 20000
	ErrorKeep  = 2000
)

type entry struct {
	Type       string          `json:"type"`
	UUID       string          `json:"uuid"`
	SessionID  string          `json:"sessionId"`
	Timestamp  string          `json:"timestamp"`
	PromptID   string          `json:"promptId"`
	RequestID  string          `json:"requestId"`
	CWD        string          `json:"cwd"`
	GitBranch  string          `json:"gitBranch"`
	Version    string          `json:"version"`
	Entrypoint string          `json:"entrypoint"`
	IsMeta     bool            `json:"isMeta"`
	AITitle    string          `json:"aiTitle"`
	Title      string          `json:"title"`
	Message    json.RawMessage `json:"message"`
}

type message struct {
	ID         string          `json:"id"`
	Model      string          `json:"model"`
	StopReason string          `json:"stop_reason"`
	Content    json.RawMessage `json:"content"`
	Usage      *struct {
		Input         int64  `json:"input_tokens"`
		Output        int64  `json:"output_tokens"`
		CacheRead     int64  `json:"cache_read_input_tokens"`
		CacheCreation int64  `json:"cache_creation_input_tokens"`
		ServiceTier   string `json:"service_tier"`
		Speed         string `json:"speed"`
		Cache         *struct {
			FiveMinutes int64 `json:"ephemeral_5m_input_tokens"`
			OneHour     int64 `json:"ephemeral_1h_input_tokens"`
		} `json:"cache_creation"`
		Details struct {
			Thinking int64 `json:"thinking_tokens"`
		} `json:"output_tokens_details"`
		Server struct {
			Searches int64 `json:"web_search_requests"`
			Fetches  int64 `json:"web_fetch_requests"`
		} `json:"server_tool_use"`
	} `json:"usage"`
}

type block struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Text      string          `json:"text"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// Transcripts is every transcript under dir: the sessions first, then their
// subagents, so a subagent's tool results find their calls.
func Transcripts(dir string) []string {
	main, _ := filepath.Glob(filepath.Join(dir, "*", "*.jsonl"))
	subagents, _ := filepath.Glob(filepath.Join(dir, "*", "*", "subagents", "*.jsonl"))
	sort.Strings(main)
	sort.Strings(subagents)
	return append(main, subagents...)
}

// Ingest reads what is new in every transcript under dir and returns how
// many lines it read.
func (s *Store) Ingest(dir string) (int, error) {
	total := 0
	var failed []error
	for _, path := range Transcripts(dir) {
		n, err := s.IngestFile(path)
		total += n
		if err != nil {
			failed = append(failed, err)
		}
	}
	return total, errors.Join(failed...)
}

func millis(ts string) int64 {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

func clip(text string, keep int) string {
	if len(text) <= keep {
		return text
	}
	return text[:keep]
}

func textOf(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []block
	_ = json.Unmarshal(raw, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// IngestFile reads what is new in one transcript.
func (s *Store) IngestFile(path string) (int, error) {
	var offset int64
	var prompt string
	err := s.db.QueryRow(`SELECT offset, prompt FROM files WHERE path = ?`, path).Scan(&offset, &prompt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() < offset { // rewritten: read it again
		offset, prompt = 0, ""
	}
	if info.Size() == offset {
		return 0, nil
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return 0, err
	}
	agent := ""
	if base := filepath.Base(path); filepath.Base(filepath.Dir(path)) == "subagents" && strings.HasPrefix(base, "agent-") {
		agent = strings.TrimSuffix(strings.TrimPrefix(base, "agent-"), ".jsonl")
	}
	project := ""
	if agent == "" {
		project = filepath.Base(filepath.Dir(path))
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	reader := bufio.NewReaderSize(file, 1<<20)
	n := 0
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			break // EOF, or a line still being written
		}
		offset += int64(len(line))
		var e entry
		if json.Unmarshal(bytes.TrimSpace(line), &e) != nil {
			continue
		}
		n++
		if err := s.apply(tx, e, &prompt, agent, project); err != nil {
			return n, err
		}
	}
	if _, err := tx.Exec(`INSERT INTO files (path, offset, prompt) VALUES (?,?,?)
		ON CONFLICT(path) DO UPDATE SET offset = excluded.offset, prompt = excluded.prompt`, path, offset, prompt); err != nil {
		return n, err
	}
	return n, tx.Commit()
}

func (s *Store) apply(tx *sql.Tx, e entry, prompt *string, agent, project string) error {
	at := millis(e.Timestamp)
	if e.Type == "ai-title" || e.Type == "custom-title" {
		title := e.AITitle
		if title == "" {
			title = e.Title
		}
		if e.SessionID == "" || title == "" {
			return nil
		}
		_, err := tx.Exec(`INSERT INTO sessions (id, title) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET title = excluded.title`, e.SessionID, title)
		return err
	}
	if (e.Type != "user" && e.Type != "assistant") || e.SessionID == "" {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO sessions (id, project, cwd, branch, version, entrypoint, first_at, last_at) VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			project = CASE WHEN project = '' THEN excluded.project ELSE project END,
			cwd = CASE WHEN cwd = '' THEN excluded.cwd ELSE cwd END,
			branch = CASE WHEN excluded.branch != '' THEN excluded.branch ELSE branch END,
			version = CASE WHEN excluded.version != '' THEN excluded.version ELSE version END,
			entrypoint = CASE WHEN entrypoint = '' THEN excluded.entrypoint ELSE entrypoint END,
			first_at = CASE WHEN first_at = 0 OR (excluded.first_at > 0 AND excluded.first_at < first_at) THEN excluded.first_at ELSE first_at END,
			last_at = max(last_at, excluded.last_at)`,
		e.SessionID, project, e.CWD, e.GitBranch, e.Version, e.Entrypoint, at, at); err != nil {
		return err
	}
	var m message
	_ = json.Unmarshal(e.Message, &m)
	if e.Type == "user" {
		if e.PromptID != "" {
			*prompt = e.PromptID
		}
		var blocks []block
		_ = json.Unmarshal(m.Content, &blocks)
		results := 0
		for _, b := range blocks {
			if b.Type != "tool_result" {
				continue
			}
			results++
			var resultText string
			if json.Unmarshal(b.Content, &resultText) != nil {
				resultText = string(b.Content)
			}
			errorText := ""
			isError := 0
			if b.IsError {
				isError, errorText = 1, clip(resultText, ErrorKeep)
			}
			if _, err := tx.Exec(`UPDATE tools SET ended_at = ?, duration_ms = max(0, ? - started_at), error = ?, result_bytes = ?, error_text = ? WHERE id = ?`,
				at, at, isError, len(resultText), errorText, b.ToolUseID); err != nil {
				return err
			}
		}
		if results == 0 && !e.IsMeta && agent == "" {
			id := *prompt
			if id == "" {
				id = e.UUID
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO prompts (id, session, at, text) VALUES (?,?,?,?)`,
				id, e.SessionID, at, clip(textOf(m.Content), PromptKeep)); err != nil {
				return err
			}
		}
		return nil
	}
	// One API call shows up once per content block, all with the same id; the
	// last holds the final output count.
	// <synthetic> is a message Claude Code makes itself (an error, an
	// interruption): no API call.
	if m.ID != "" && m.Usage != nil && m.Model != "<synthetic>" {
		u := m.Usage
		write5m, write1h := u.CacheCreation, int64(0)
		if u.Cache != nil {
			write5m, write1h = u.Cache.FiveMinutes, u.Cache.OneHour
		}
		if _, err := tx.Exec(`INSERT INTO calls (message_id, request_id, session, prompt, agent, at, model, input, output, cache_read,
				cache_write_5m, cache_write_1h, thinking, web_searches, web_fetches, service_tier, speed, stop_reason)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(message_id) DO UPDATE SET output = excluded.output, thinking = excluded.thinking,
				stop_reason = CASE WHEN excluded.stop_reason != '' THEN excluded.stop_reason ELSE stop_reason END`,
			m.ID, e.RequestID, e.SessionID, *prompt, agent, at, m.Model, u.Input, u.Output, u.CacheRead,
			write5m, write1h, u.Details.Thinking, u.Server.Searches, u.Server.Fetches, u.ServiceTier, u.Speed, m.StopReason); err != nil {
			return err
		}
	}
	var blocks []block
	_ = json.Unmarshal(m.Content, &blocks)
	if reply := textOf(m.Content); m.ID != "" && m.Model != "<synthetic>" && strings.TrimSpace(reply) != "" {
		key := e.UUID
		if key == "" {
			key = m.ID + ":" + e.Timestamp
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO replies (uuid, message_id, session, prompt, agent, at, text) VALUES (?,?,?,?,?,?,?)`,
			key, m.ID, e.SessionID, *prompt, agent, at, clip(reply, ReplyKeep)); err != nil {
			return err
		}
	}
	for _, b := range blocks {
		if b.Type != "tool_use" || b.ID == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO tools (id, session, prompt, message_id, agent, name, input, started_at) VALUES (?,?,?,?,?,?,?,?)`,
			b.ID, e.SessionID, *prompt, m.ID, agent, b.Name, clip(string(b.Input), InputKeep), at); err != nil {
			return err
		}
	}
	return nil
}
