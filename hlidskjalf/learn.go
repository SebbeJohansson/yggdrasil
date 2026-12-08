package hlidskjalf

// Learning: once a session has been quiet for a while, Haiku (through
// Sindri's POST /v1/complete) reads a digest of it (the prompts, what the
// model wrote, the tools that failed and the files it changed) and writes
// down up to five things worth knowing later, each with what it is about.
// Those learnings, Claude Code's memory files and the sessions they came
// from make the graph (graph.go).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const learnSchema = `
CREATE TABLE IF NOT EXISTS learnings (
	id INTEGER PRIMARY KEY,
	session TEXT NOT NULL,
	at INTEGER NOT NULL,
	type TEXT NOT NULL,
	text TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS learnings_by_session ON learnings (session);
CREATE TABLE IF NOT EXISTS learning_about (
	learning INTEGER NOT NULL,
	name TEXT NOT NULL,
	PRIMARY KEY (learning, name)
);
-- A session read for learnings: done, or failed so many times.
CREATE TABLE IF NOT EXISTS learned (
	session TEXT PRIMARY KEY,
	at INTEGER NOT NULL,
	done INTEGER NOT NULL DEFAULT 0,
	attempts INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT ''
);
`

// Learning settings.
const (
	// LearnQuiet is how long a session has had nothing new before it is read.
	LearnQuiet = 30 * time.Minute
	// LearnTries is how many unusable answers a session gets.
	LearnTries = 3
	// DigestKeep is the most of a session Haiku is given, in bytes.
	DigestKeep = 24000
	// LearnMax is the most learnings kept from one session.
	LearnMax = 5
)

// Learning types.
var learningTypes = map[string]bool{"fix": true, "decision": true, "gotcha": true, "fact": true}

// Learning is one thing a session taught.
type Learning struct {
	Type  string   `json:"type"`
	Text  string   `json:"text"`
	About []string `json:"about"`
}

// LearnStatus is how far learning has come.
type LearnStatus struct {
	On      bool  `json:"on"`
	Done    int64 `json:"done"`
	Pending int64 `json:"pending"`
	Failed  int64 `json:"failed"`
}

// yours is the sessions you or Sindri's agents had: not one-shot answers
// a part asked for.
const yours = `(a.caller IS NULL OR a.caller = '' OR a.caller = 'agent')`

// ToLearn is up to limit sessions to read, the latest first: yours, with a
// prompt, quiet since before, not done and not failed LearnTries times.
func (s *Store) ToLearn(before int64, limit int) ([]string, error) {
	rows, err := s.db.Query(`SELECT s.id FROM sessions s LEFT JOIN attributions a ON a.session = s.id LEFT JOIN learned l ON l.session = s.id
		WHERE s.last_at < ? AND `+yours+` AND COALESCE(l.done, 0) = 0 AND COALESCE(l.attempts, 0) < ?
			AND EXISTS (SELECT 1 FROM prompts p WHERE p.session = s.id)
		ORDER BY s.last_at DESC LIMIT ?`, before, LearnTries, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// LearnStatus counts the sessions done, waiting and given up on.
func (s *Store) LearnStatus() (LearnStatus, error) {
	var st LearnStatus
	err := s.db.QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN COALESCE(l.done, 0) = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN COALESCE(l.done, 0) = 0 AND COALESCE(l.attempts, 0) < ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN COALESCE(l.done, 0) = 0 AND COALESCE(l.attempts, 0) >= ? THEN 1 ELSE 0 END), 0)
		FROM sessions s LEFT JOIN attributions a ON a.session = s.id LEFT JOIN learned l ON l.session = s.id
		WHERE `+yours+` AND EXISTS (SELECT 1 FROM prompts p WHERE p.session = s.id)`, LearnTries, LearnTries).Scan(&st.Done, &st.Pending, &st.Failed)
	return st, err
}

// Digest is a session written out for Haiku, at most DigestKeep bytes: where
// it ran, each prompt with what the model wrote, the tools that failed and
// the files changed.
func (s *Store) Digest(session string) (string, error) {
	var cwd, branch, title string
	err := s.db.QueryRow(`SELECT cwd, branch, title FROM sessions WHERE id = ?`, session).Scan(&cwd, &branch, &title)
	if err != nil {
		return "", err
	}
	type turn struct {
		id, text, replies string
		failed            []string
	}
	var turns []turn
	rows, err := s.db.Query(`SELECT id, text FROM prompts WHERE session = ? ORDER BY at`, session)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var t turn
		if err := rows.Scan(&t.id, &t.text); err != nil {
			rows.Close()
			return "", err
		}
		turns = append(turns, t)
	}
	rows.Close()
	for i := range turns {
		// Only the main conversation's replies: a subagent's are its notes.
		if err := s.db.QueryRow(`SELECT COALESCE(group_concat(text, char(10)), '') FROM (SELECT text FROM replies WHERE prompt = ? AND session = ? AND agent = '' ORDER BY at, uuid)`,
			turns[i].id, session).Scan(&turns[i].replies); err != nil {
			return "", err
		}
		failed, err := s.db.Query(`SELECT name, error_text FROM tools WHERE prompt = ? AND session = ? AND error = 1 ORDER BY started_at LIMIT 5`, turns[i].id, session)
		if err != nil {
			return "", err
		}
		for failed.Next() {
			var name, text string
			if err := failed.Scan(&name, &text); err != nil {
				failed.Close()
				return "", err
			}
			turns[i].failed = append(turns[i].failed, name+": "+oneLineClip(text, 200))
		}
		failed.Close()
	}
	files, err := s.editedFiles(session)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Folder: %s\n", cwd)
	if branch != "" {
		fmt.Fprintf(&b, "Branch: %s\n", branch)
	}
	if title != "" {
		fmt.Fprintf(&b, "Title: %s\n", title)
	}
	if len(files) > 0 {
		if len(files) > 30 {
			files = files[:30]
		}
		fmt.Fprintf(&b, "Files changed: %s\n", strings.Join(files, ", "))
	}
	// Each turn gets an even share of what is left; a short one leaves more for the rest.
	left := DigestKeep - b.Len()
	for i, t := range turns {
		share := left / (len(turns) - i)
		var part strings.Builder
		fmt.Fprintf(&part, "\n## Prompt %d\n%s\n", i+1, clip(strings.TrimSpace(t.text), max(share/3, 300)))
		if len(t.failed) > 0 {
			fmt.Fprintf(&part, "Failed: %s\n", strings.Join(t.failed, "; "))
		}
		if t.replies != "" {
			room := share - part.Len() - 20
			if room > 200 {
				fmt.Fprintf(&part, "Claude wrote:\n%s\n", clipMiddle(strings.TrimSpace(t.replies), room))
			}
		}
		text := clip(part.String(), max(share, 0))
		b.WriteString(text)
		left -= len(text)
	}
	return clip(b.String(), DigestKeep), nil
}

func oneLineClip(text string, keep int) string {
	return clip(strings.Join(strings.Fields(text), " "), keep)
}

// clipMiddle keeps the start and the end: a reply's conclusion is often last.
func clipMiddle(text string, keep int) string {
	if len(text) <= keep {
		return text
	}
	head := keep * 2 / 3
	tail := keep - head - 5
	return text[:head] + "\n…\n" + text[len(text)-tail:]
}

// editedFiles is the files a session changed, in the order first changed.
func (s *Store) editedFiles(session string) ([]string, error) {
	rows, err := s.db.Query(`SELECT input FROM tools WHERE session = ? AND name IN ('Edit','Write','MultiEdit','NotebookEdit') ORDER BY started_at`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var files []string
	for rows.Next() {
		var input string
		if err := rows.Scan(&input); err != nil {
			return nil, err
		}
		if path := filePath(input); path != "" && !seen[path] {
			seen[path] = true
			files = append(files, path)
		}
	}
	return files, rows.Err()
}

// filePath is the file_path (or notebook_path) in a tool's input.
func filePath(input string) string {
	var in struct {
		File     string `json:"file_path"`
		Notebook string `json:"notebook_path"`
	}
	_ = json.Unmarshal([]byte(input), &in)
	if in.File != "" {
		return filepath.Clean(in.File)
	}
	if in.Notebook != "" {
		return filepath.Clean(in.Notebook)
	}
	return ""
}

// learnSystem is what Haiku is told.
const learnSystem = `You read a record of one Claude Code session: the prompts a developer typed, what Claude wrote back, tools that failed and files changed. Write down what was learned that would help someone working in this code later.

Kinds:
- fix: a problem, its cause and the fix.
- decision: a choice that was made, and why.
- gotcha: something that behaved in a surprising way.
- fact: how something in the code, the tools or the setup works.

Rules:
- 0 to 5 items. An empty list is right for a session with nothing lasting (a quick question, chit-chat, routine edits).
- Each text is one or two plain sentences that stand on their own: name the specific file, function, setting, tool or service.
- Skip what was only true for that moment (a test count, "now running", progress).
- about: 1 to 4 short names of what the item is about: files (the path as written), functions, tools, libraries, services or concepts. Lowercase, except file paths and code identifiers.

Answer with one JSON object only, no prose and no code fences:
{"learnings":[{"type":"fix","text":"...","about":["..."]}]}`

// CompleteFunc asks a model for one answer.
type CompleteFunc func(ctx context.Context, system, prompt, session string) (string, error)

// ErrUnusable is an answer that is not the JSON asked for.
var ErrUnusable = errors.New("not the JSON asked for")

// ParseLearnings reads Haiku's answer: the learnings it found, cleaned up.
func ParseLearnings(answer string) ([]Learning, error) {
	text := strings.TrimSpace(answer)
	if start, end := strings.Index(text, "{"), strings.LastIndex(text, "}"); start >= 0 && end > start {
		text = text[start : end+1]
	}
	var parsed struct {
		Learnings []Learning `json:"learnings"`
	}
	if err := json.Unmarshal([]byte(text), &parsed); err != nil || parsed.Learnings == nil && !strings.Contains(text, `"learnings"`) {
		return nil, fmt.Errorf("%w: %s", ErrUnusable, oneLineClip(answer, 120))
	}
	var out []Learning
	for _, l := range parsed.Learnings {
		l.Type = strings.ToLower(strings.TrimSpace(l.Type))
		l.Text = strings.TrimSpace(l.Text)
		if !learningTypes[l.Type] || l.Text == "" {
			continue
		}
		var about []string
		seen := map[string]bool{}
		for _, name := range l.About {
			name = strings.TrimSpace(name)
			key := strings.ToLower(name)
			if name == "" || len(name) > 120 || seen[key] {
				continue
			}
			seen[key] = true
			about = append(about, name)
			if len(about) == 4 {
				break
			}
		}
		l.About = about
		out = append(out, l)
		if len(out) == LearnMax {
			break
		}
	}
	return out, nil
}

// SaveLearnings stores a session's learnings and marks it done; reading it
// again replaces them.
func (s *Store) SaveLearnings(session string, learnings []Learning) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM learning_about WHERE learning IN (SELECT id FROM learnings WHERE session = ?)`, session); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM learnings WHERE session = ?`, session); err != nil {
		return err
	}
	var at int64
	if err := tx.QueryRow(`SELECT last_at FROM sessions WHERE id = ?`, session).Scan(&at); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, l := range learnings {
		result, err := tx.Exec(`INSERT INTO learnings (session, at, type, text) VALUES (?,?,?,?)`, session, at, l.Type, l.Text)
		if err != nil {
			return err
		}
		id, _ := result.LastInsertId()
		for _, name := range l.About {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO learning_about (learning, name) VALUES (?,?)`, id, name); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO learned (session, at, done, attempts) VALUES (?,?,1,1)
		ON CONFLICT(session) DO UPDATE SET at = excluded.at, done = 1, attempts = attempts + 1, error = ''`, session, s.ms()); err != nil {
		return err
	}
	return tx.Commit()
}

// LearnFailed counts an unusable answer for a session.
func (s *Store) LearnFailed(session string, reason error) error {
	_, err := s.db.Exec(`INSERT INTO learned (session, at, attempts, error) VALUES (?,?,1,?)
		ON CONFLICT(session) DO UPDATE SET at = excluded.at, attempts = attempts + 1, error = excluded.error`, session, s.ms(), clip(reason.Error(), 500))
	return err
}

// Learn reads up to batch quiet sessions for learnings. It waits while the
// plan's most used window is at AlertAt or more, so learning never eats the
// last of it. A call that fails (Sindri down) stops the run and counts
// nothing; an unusable answer counts as a try.
func (h *Hlidskjalf) Learn(ctx context.Context, batch int) (int, error) {
	if h.Complete == nil {
		return 0, nil
	}
	if h.AlertAt > 0 {
		plan, err := h.Store.Plan()
		if err != nil {
			return 0, err
		}
		if _, top := plan.Highest(); top != nil && top.UsedPercent >= h.AlertAt {
			return 0, nil
		}
	}
	sessions, err := h.Store.ToLearn(h.Store.now().Add(-LearnQuiet).UnixMilli(), batch)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, session := range sessions {
		digest, err := h.Store.Digest(session)
		if err != nil {
			return done, err
		}
		answer, err := h.Complete(ctx, learnSystem, digest, session)
		if err != nil {
			return done, fmt.Errorf("learn %s: %w", session, err)
		}
		learnings, err := ParseLearnings(answer)
		if err != nil {
			if err := h.Store.LearnFailed(session, err); err != nil {
				return done, err
			}
			continue
		}
		if err := h.Store.SaveLearnings(session, learnings); err != nil {
			return done, err
		}
		done++
	}
	return done, nil
}
