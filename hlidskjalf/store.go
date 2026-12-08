package hlidskjalf

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	project TEXT NOT NULL DEFAULT '',
	cwd TEXT NOT NULL DEFAULT '',
	branch TEXT NOT NULL DEFAULT '',
	version TEXT NOT NULL DEFAULT '',
	entrypoint TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	first_at INTEGER NOT NULL DEFAULT 0,
	last_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS prompts (
	id TEXT PRIMARY KEY,
	session TEXT NOT NULL,
	at INTEGER NOT NULL,
	text TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS prompts_by_at ON prompts (at);
CREATE TABLE IF NOT EXISTS calls (
	message_id TEXT PRIMARY KEY,
	request_id TEXT NOT NULL DEFAULT '',
	session TEXT NOT NULL,
	prompt TEXT NOT NULL DEFAULT '',
	agent TEXT NOT NULL DEFAULT '',
	at INTEGER NOT NULL,
	model TEXT NOT NULL DEFAULT '',
	input INTEGER NOT NULL DEFAULT 0,
	output INTEGER NOT NULL DEFAULT 0,
	cache_read INTEGER NOT NULL DEFAULT 0,
	cache_write_5m INTEGER NOT NULL DEFAULT 0,
	cache_write_1h INTEGER NOT NULL DEFAULT 0,
	thinking INTEGER NOT NULL DEFAULT 0,
	web_searches INTEGER NOT NULL DEFAULT 0,
	web_fetches INTEGER NOT NULL DEFAULT 0,
	service_tier TEXT NOT NULL DEFAULT '',
	speed TEXT NOT NULL DEFAULT '',
	stop_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS calls_by_at ON calls (at);
CREATE INDEX IF NOT EXISTS calls_by_prompt ON calls (prompt);
CREATE TABLE IF NOT EXISTS tools (
	id TEXT PRIMARY KEY,
	session TEXT NOT NULL,
	prompt TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL DEFAULT '',
	agent TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL,
	input TEXT NOT NULL DEFAULT '',
	started_at INTEGER NOT NULL,
	ended_at INTEGER,
	duration_ms INTEGER,
	error INTEGER NOT NULL DEFAULT 0,
	result_bytes INTEGER NOT NULL DEFAULT 0,
	error_text TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS tools_by_at ON tools (started_at);
CREATE INDEX IF NOT EXISTS tools_by_prompt ON tools (prompt);
CREATE TABLE IF NOT EXISTS plan (
	id INTEGER PRIMARY KEY,
	at INTEGER NOT NULL,
	session TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	five_hour REAL,
	five_hour_resets INTEGER,
	seven_day REAL,
	seven_day_resets INTEGER,
	spend REAL,
	spend_resets INTEGER,
	spend_used_usd REAL,
	spend_limit_usd REAL,
	spend_period TEXT
);
CREATE TABLE IF NOT EXISTS attributions (
	session TEXT PRIMARY KEY,
	at INTEGER NOT NULL,
	caller TEXT NOT NULL DEFAULT '',
	feature TEXT NOT NULL DEFAULT '',
	agent TEXT NOT NULL DEFAULT '',
	goal_id INTEGER
);
CREATE TABLE IF NOT EXISTS files (
	path TEXT PRIMARY KEY,
	offset INTEGER NOT NULL,
	prompt TEXT NOT NULL DEFAULT ''
);
-- What the model wrote: one row per text block (a transcript line), so
-- reading a line twice changes nothing. Thinking is not here: Claude Code
-- keeps only its signature.
CREATE TABLE IF NOT EXISTS replies (
	uuid TEXT PRIMARY KEY,
	message_id TEXT NOT NULL,
	session TEXT NOT NULL,
	prompt TEXT NOT NULL DEFAULT '',
	agent TEXT NOT NULL DEFAULT '',
	at INTEGER NOT NULL,
	text TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS replies_by_message ON replies (message_id);
`

// version is the schema's version. Going to 1 (replies) reads every
// transcript again from the start, so replies are kept for those Claude Code
// still has; reading again changes nothing else.
const version = 1

// Store is Hliðskjálf's database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// OpenStore opens (and creates) the database; ":memory:" for tests.
func OpenStore(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + learnSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("hlidskjalf schema: %w", err)
	}
	var have int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&have); err != nil {
		db.Close()
		return nil, err
	}
	if have < 1 {
		if _, err := db.Exec(`UPDATE files SET offset = 0, prompt = ''`); err != nil {
			db.Close()
			return nil, fmt.Errorf("hlidskjalf: read again for replies: %w", err)
		}
	}
	if have < version {
		if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
			db.Close()
			return nil, err
		}
	}
	if path != ":memory:" {
		// Prompts, replies and tool inputs are yours alone.
		_ = os.Chmod(path, 0o600)
	}
	return &Store{db: db, now: time.Now}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) ms() int64 { return s.now().UnixMilli() }
