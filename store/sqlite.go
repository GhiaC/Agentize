package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ghiac/agentize/debuger"
	"github.com/ghiac/agentize/log"
	"github.com/ghiac/agentize/model"
	_ "modernc.org/sqlite"
)

// execWrite executes a write statement, retrying with exponential backoff when
// SQLite reports lock/busy contention. The busy_timeout pragma handles most
// contention in-engine; this guards the rare cases that still surface.
func (s *SQLiteStore) execWrite(query string, args ...interface{}) (sql.Result, error) {
	backoff := 50 * time.Millisecond
	var res sql.Result
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		res, err = s.db.Exec(query, args...)
		if err == nil || !isSQLiteBusy(err) {
			return res, err
		}
		log.Log.Warnf("store: sqlite busy (attempt %d), retrying in %s: %v", attempt+1, backoff, err)
		time.Sleep(backoff)
		backoff *= 2
	}
	return res, err
}

// isSQLiteBusy reports whether err is a lock-contention error worth retrying.
func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "SQLITE_BUSY")
}

// SQLiteStore is a SQLite implementation of SessionStore
// It stores sessions in a SQLite database with JSON serialization
type SQLiteStore struct {
	db     *sql.DB
	mu     sync.RWMutex
	path   string
	quotas Quotas

	// UserNodes tracks visited nodes for each user (user-level, not session-level)
	userNodes sync.Map
	// userLock maps userID → *sync.Mutex. Entries are created with LoadOrStore
	// and never deleted (the per-user mutex footprint is tiny), so a lock can
	// never be removed between lookup and use.
	userLock sync.Map
}

// NewSQLiteStore creates a new SQLite session store
// If dbPath is empty, it uses ":memory:" for in-memory database
// For file-based storage, use a path like "./data/sessions.db"
// The function automatically creates the directory if it doesn't exist
func NewSQLiteStore(dbPath string) (*SQLiteStore, error) {
	if dbPath == "" {
		dbPath = ":memory:"
	}

	// For file-based storage (not in-memory), ensure directory exists
	if dbPath != ":memory:" {
		dir := filepath.Dir(dbPath)
		if dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return nil, fmt.Errorf("failed to create directory for database: %w", err)
			}
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Explicit pool sizing. An in-memory database exists per connection, so the
	// pool MUST be a single connection or different conns would see different
	// databases. For file databases WAL allows concurrent readers alongside a
	// writer, so a small pool is safe and avoids fd churn.
	if dbPath == ":memory:" {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)
		db.SetConnMaxLifetime(time.Hour)
	}

	store := &SQLiteStore{
		db:   db,
		path: dbPath,
	}

	// WAL mode (readers don't block the writer) and a busy timeout so writes
	// under contention wait instead of failing with "database is locked".
	// journal_mode is a no-op for in-memory databases.
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;`); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to apply pragmas: %w", err)
	}

	// Create tables and run versioned migrations (fail fast, never silent).
	if err := store.initSchema(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to initialize schema: %w", err)
	}

	return store, nil
}

// SetQuotas configures storage quotas (zero values = unlimited). See Quotas.
func (s *SQLiteStore) SetQuotas(q Quotas) { s.quotas = q }

// Path returns the SQLite database path (":memory:" for in-memory stores). Used
// by the debug dashboard to report where session/file metadata is persisted.
func (s *SQLiteStore) Path() string {
	return s.path
}

// BackendInfo describes this backend for diagnostics and the debug dashboard.
func (s *SQLiteStore) BackendInfo() debuger.BackendInfo {
	return debuger.BackendInfo{Type: "SQLite", Location: sqlitePathLabel(s.path)}
}

// initSchema creates the necessary tables
func (s *SQLiteStore) initSchema() error {
	schema := `
	CREATE TABLE IF NOT EXISTS sessions (
		session_id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		agent_type TEXT NOT NULL,
		session_seq INTEGER NOT NULL DEFAULT 0,
		data TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	
	CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id);
	CREATE INDEX IF NOT EXISTS idx_sessions_updated_at ON sessions(updated_at);
	CREATE INDEX IF NOT EXISTS idx_sessions_user_agent ON sessions(user_id, agent_type);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_user_core ON sessions(user_id, agent_type) WHERE agent_type = 'core';
	
	CREATE TABLE IF NOT EXISTS users (
		user_id TEXT PRIMARY KEY,
		data TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	
	CREATE TABLE IF NOT EXISTS messages (
		message_id TEXT PRIMARY KEY,
		seq_id INTEGER DEFAULT 0,
		user_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		role TEXT NOT NULL,
		content TEXT NOT NULL,
		model TEXT,
		agent_type TEXT DEFAULT '',
		content_type TEXT DEFAULT '',
		prompt_tokens INTEGER DEFAULT 0,
		completion_tokens INTEGER DEFAULT 0,
		total_tokens INTEGER DEFAULT 0,
		request_model TEXT,
		max_tokens INTEGER,
		temperature REAL,
		has_tool_calls INTEGER DEFAULT 0,
		finish_reason TEXT,
		created_at INTEGER NOT NULL
	);
	
	CREATE INDEX IF NOT EXISTS idx_messages_user_id ON messages(user_id);
	CREATE INDEX IF NOT EXISTS idx_messages_session_id ON messages(session_id);
	CREATE INDEX IF NOT EXISTS idx_messages_created_at ON messages(created_at);
	
	CREATE TABLE IF NOT EXISTS opened_files (
		file_id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		user_id TEXT NOT NULL,
		file_path TEXT NOT NULL,
		file_name TEXT,
		opened_at INTEGER NOT NULL,
		closed_at INTEGER,
		is_open INTEGER DEFAULT 1
	);
	
	CREATE INDEX IF NOT EXISTS idx_opened_files_session_id ON opened_files(session_id);
	CREATE INDEX IF NOT EXISTS idx_opened_files_user_id ON opened_files(user_id);
	CREATE INDEX IF NOT EXISTS idx_opened_files_file_path ON opened_files(file_path);
	CREATE INDEX IF NOT EXISTS idx_opened_files_is_open ON opened_files(is_open);

	CREATE TABLE IF NOT EXISTS user_files (
		file_id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		name TEXT,
		mime_type TEXT,
		size INTEGER DEFAULT 0,
		storage_key TEXT NOT NULL,
		source TEXT DEFAULT 'uploaded',
		parent_file_id TEXT DEFAULT '',
		summary TEXT,
		created_at INTEGER NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_user_files_user_id ON user_files(user_id);
	CREATE INDEX IF NOT EXISTS idx_user_files_session_id ON user_files(session_id);
	CREATE INDEX IF NOT EXISTS idx_user_files_created_at ON user_files(created_at);

	CREATE TABLE IF NOT EXISTS tool_calls (
		tool_call_id TEXT PRIMARY KEY,
		tool_id TEXT DEFAULT '',
		message_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		user_id TEXT NOT NULL,
		agent_type TEXT DEFAULT '',
		function_name TEXT NOT NULL,
		arguments TEXT NOT NULL,
		response TEXT DEFAULT '',
		response_length INTEGER DEFAULT 0,
		duration_ms INTEGER DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	
	CREATE INDEX IF NOT EXISTS idx_tool_calls_message_id ON tool_calls(message_id);
	CREATE INDEX IF NOT EXISTS idx_tool_calls_session_id ON tool_calls(session_id);
	CREATE INDEX IF NOT EXISTS idx_tool_calls_user_id ON tool_calls(user_id);
	CREATE INDEX IF NOT EXISTS idx_tool_calls_created_at ON tool_calls(created_at);
	
	CREATE TABLE IF NOT EXISTS summarization_logs (
		log_id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		user_id TEXT NOT NULL,
		session_title TEXT,
		previous_summary TEXT,
		previous_tags TEXT,
		messages_before_count INTEGER DEFAULT 0,
		messages_after_count INTEGER DEFAULT 0,
		archived_messages_count INTEGER DEFAULT 0,
		prompt_sent TEXT NOT NULL,
		response_received TEXT,
		model_used TEXT NOT NULL,
		requested_model TEXT,
		generated_summary TEXT,
		generated_tags TEXT,
		generated_title TEXT,
		prompt_tokens INTEGER DEFAULT 0,
		completion_tokens INTEGER DEFAULT 0,
		total_tokens INTEGER DEFAULT 0,
		duration_ms INTEGER DEFAULT 0,
		status TEXT NOT NULL,
		error_message TEXT,
		summarization_type TEXT,
		created_at INTEGER NOT NULL,
		completed_at INTEGER
	);
	
	CREATE INDEX IF NOT EXISTS idx_summarization_logs_session_id ON summarization_logs(session_id);
	CREATE INDEX IF NOT EXISTS idx_summarization_logs_user_id ON summarization_logs(user_id);
	CREATE INDEX IF NOT EXISTS idx_summarization_logs_created_at ON summarization_logs(created_at);
	CREATE INDEX IF NOT EXISTS idx_summarization_logs_status ON summarization_logs(status);
	`

	_, err := s.db.Exec(schema)
	if err != nil {
		return err
	}

	// Versioned migrations: each runs once, is recorded in schema_version, and
	// aborts startup on failure instead of silently leaving a partial schema.
	return s.runMigrations()
}

// sqliteMigration is one schema change: applied inside a transaction, recorded
// in schema_version, executed exactly once per database.
type sqliteMigration struct {
	version int
	desc    string
	apply   func(tx *sql.Tx) error
}

// addColumns adds each "name TYPE ..." definition to table when the column does
// not already exist. Genuinely idempotent: fresh databases create these columns
// in the base schema, so the skip is silent at debug level only.
func addColumns(tx *sql.Tx, table string, defs ...string) error {
	existing := make(map[string]bool)
	rows, err := tx.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", table, err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		existing[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, def := range defs {
		col := strings.Fields(def)[0]
		if existing[col] {
			log.Log.Debugf("store: migration: %s.%s already exists, skipping", table, col)
			continue
		}
		if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s`, table, def)); err != nil {
			return fmt.Errorf("add column %s.%s: %w", table, col, err)
		}
	}
	return nil
}

func execAll(tx *sql.Tx, stmts ...string) error {
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("%q: %w", stmt, err)
		}
	}
	return nil
}

// sqliteMigrations is the ordered, append-only migration list. NEVER reorder or
// edit an applied entry — append a new version instead.
var sqliteMigrations = []sqliteMigration{
	{1, "retired message-quality migration", func(tx *sql.Tx) error { return nil }},
	{2, "summarization_logs detail columns + status index", func(tx *sql.Tx) error {
		if err := addColumns(tx, "summarization_logs",
			`session_title TEXT`, `previous_summary TEXT`, `previous_tags TEXT`,
			`messages_before_count INTEGER DEFAULT 0`, `messages_after_count INTEGER DEFAULT 0`,
			`archived_messages_count INTEGER DEFAULT 0`, `requested_model TEXT`,
			`generated_summary TEXT`, `generated_tags TEXT`, `generated_title TEXT`,
			`duration_ms INTEGER DEFAULT 0`, `summarization_type TEXT`, `completed_at INTEGER`,
		); err != nil {
			return err
		}
		return execAll(tx, `CREATE INDEX IF NOT EXISTS idx_summarization_logs_status ON summarization_logs(status)`)
	}},
	{3, "messages/tool_calls type + telemetry columns", func(tx *sql.Tx) error {
		if err := addColumns(tx, "messages", `agent_type TEXT DEFAULT ''`, `content_type TEXT DEFAULT ''`); err != nil {
			return err
		}
		return addColumns(tx, "tool_calls",
			`agent_type TEXT DEFAULT ''`, `response_length INTEGER DEFAULT 0`,
			`duration_ms INTEGER DEFAULT 0`, `tool_id TEXT DEFAULT ''`,
			`status TEXT DEFAULT 'pending'`, `error TEXT DEFAULT ''`,
		)
	}},
	{4, "messages.seq_id", func(tx *sql.Tx) error {
		return addColumns(tx, "messages", `seq_id INTEGER DEFAULT 0`)
	}},
	{5, "sessions.session_seq + (user_id, agent_type) index", func(tx *sql.Tx) error {
		if err := addColumns(tx, "sessions", `session_seq INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
		return execAll(tx, `CREATE INDEX IF NOT EXISTS idx_sessions_user_agent ON sessions(user_id, agent_type)`)
	}},
	{6, "tool_calls.display_label", func(tx *sql.Tx) error {
		return addColumns(tx, "tool_calls", `display_label TEXT DEFAULT ''`)
	}},
	{7, "user_files.parent_file_id", func(tx *sql.Tx) error {
		return addColumns(tx, "user_files", `parent_file_id TEXT DEFAULT ''`)
	}},
	{8, "route_traces table", func(tx *sql.Tx) error {
		return execAll(tx, `
		CREATE TABLE IF NOT EXISTS route_traces (
			trace_id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			status TEXT DEFAULT '',
			data TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)`,
			`CREATE INDEX IF NOT EXISTS idx_route_traces_session_id ON route_traces(session_id)`,
			`CREATE INDEX IF NOT EXISTS idx_route_traces_user_id ON route_traces(user_id)`,
			`CREATE INDEX IF NOT EXISTS idx_route_traces_created_at ON route_traces(created_at)`,
		)
	}},
	{9, "opened_files (session_id, is_open) compound index", func(tx *sql.Tx) error {
		return execAll(tx, `CREATE INDEX IF NOT EXISTS idx_opened_files_session_open ON opened_files(session_id, is_open)`)
	}},
	{10, "messages (session_id, seq_id) index for pagination", func(tx *sql.Tx) error {
		return execAll(tx, `CREATE INDEX IF NOT EXISTS idx_messages_session_seq ON messages(session_id, seq_id)`)
	}},
	{11, "reviews table", func(tx *sql.Tx) error {
		return execAll(tx, `
		CREATE TABLE IF NOT EXISTS reviews (
			request_id TEXT PRIMARY KEY,
			session_id TEXT DEFAULT '',
			user_id TEXT DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending',
			data TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			decided_at INTEGER DEFAULT 0
		)`,
			`CREATE INDEX IF NOT EXISTS idx_reviews_user_status ON reviews(user_id, status)`,
			`CREATE INDEX IF NOT EXISTS idx_reviews_status ON reviews(status)`,
			`CREATE INDEX IF NOT EXISTS idx_reviews_created_at ON reviews(created_at)`,
		)
	}},
	{12, "task schedules and run history", func(tx *sql.Tx) error {
		return execAll(tx, `
		CREATE TABLE IF NOT EXISTS task_schedules (
			schedule_id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			status TEXT NOT NULL,
			next_run_at INTEGER NOT NULL,
			data TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
			`CREATE INDEX IF NOT EXISTS idx_task_schedules_user_id ON task_schedules(user_id)`,
			`CREATE INDEX IF NOT EXISTS idx_task_schedules_status_next ON task_schedules(status, next_run_at)`,
			`CREATE INDEX IF NOT EXISTS idx_task_schedules_created_at ON task_schedules(created_at)`,
			`
		CREATE TABLE IF NOT EXISTS task_schedule_runs (
			run_id TEXT PRIMARY KEY,
			schedule_id TEXT NOT NULL,
			status TEXT NOT NULL,
			data TEXT NOT NULL,
			started_at INTEGER NOT NULL,
			completed_at INTEGER DEFAULT 0
		)`,
			`CREATE INDEX IF NOT EXISTS idx_task_schedule_runs_schedule_started ON task_schedule_runs(schedule_id, started_at DESC)`,
		)
	}},
	{13, "durable Core workflow DAGs", func(tx *sql.Tx) error {
		return execAll(tx, `
		CREATE TABLE IF NOT EXISTS workflow_runs (
			workflow_id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			status TEXT NOT NULL,
			data TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
			`CREATE INDEX IF NOT EXISTS idx_workflow_runs_user_created ON workflow_runs(user_id, created_at DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_workflow_runs_session_created ON workflow_runs(session_id, created_at DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_workflow_runs_status_updated ON workflow_runs(status, updated_at DESC)`,
		)
	}},
	{14, "conversations table", func(tx *sql.Tx) error {
		return execAll(tx, `
		CREATE TABLE IF NOT EXISTS conversations (
			conversation_id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			conversation_seq INTEGER NOT NULL DEFAULT 0,
			title TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			archived INTEGER NOT NULL DEFAULT 0,
			data TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
			`CREATE INDEX IF NOT EXISTS idx_conversations_user_updated ON conversations(user_id, updated_at DESC)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_conversations_session_id ON conversations(session_id)`,
		)
	}},
	{15, "tool_calls.user_message_id", func(tx *sql.Tx) error {
		if err := addColumns(tx, "tool_calls", `user_message_id TEXT DEFAULT ''`); err != nil {
			return err
		}
		return execAll(tx, `CREATE INDEX IF NOT EXISTS idx_tool_calls_user_message_id ON tool_calls(user_message_id)`)
	}},
	{16, "messages.metadata", func(tx *sql.Tx) error {
		return addColumns(tx, "messages", `metadata TEXT DEFAULT ''`)
	}},
	{17, "composite keys so numeric ids are unique per user/session/message", applySQLiteScopedKeys},
	{18, "task_schedule_runs.user_id so numeric schedule ids stay per owner", applySQLiteTaskScheduleRunUserIDs},
	{19, "durable session execution queue", func(tx *sql.Tx) error {
		return execAll(tx, `
		CREATE TABLE IF NOT EXISTS session_execution (
			user_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			next_admission_seq INTEGER NOT NULL DEFAULT 1,
			active_run_id TEXT NOT NULL DEFAULT '',
			revision INTEGER NOT NULL DEFAULT 0,
			lease_owner TEXT NOT NULL DEFAULT '',
			lease_expires INTEGER NOT NULL DEFAULT 0,
			fence INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (user_id, session_id)
		)`, `
		CREATE TABLE IF NOT EXISTS session_runs (
			run_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			admission_seq INTEGER NOT NULL,
			origin_kind TEXT NOT NULL DEFAULT '',
			idempotency_key TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL,
			status TEXT NOT NULL,
			phase TEXT NOT NULL DEFAULT '',
			version INTEGER NOT NULL DEFAULT 1,
			fence INTEGER NOT NULL DEFAULT 0,
			attempts INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, session_id, run_id)
		)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_session_runs_admission ON session_runs(user_id, session_id, admission_seq)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_session_runs_idempotency ON session_runs(user_id, session_id, idempotency_key) WHERE idempotency_key <> ''`,
			`CREATE INDEX IF NOT EXISTS idx_session_runs_status ON session_runs(user_id, session_id, status, admission_seq)`, `
		CREATE TABLE IF NOT EXISTS session_run_events (
			event_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			run_id TEXT NOT NULL,
			event_seq INTEGER NOT NULL,
			event_type TEXT NOT NULL,
			payload TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, session_id, event_id)
		)`)
	}},
	{20, "durable admission metadata", func(tx *sql.Tx) error {
		return addColumns(tx, "session_runs", `metadata TEXT NOT NULL DEFAULT '{}'`)
	}},
	{21, "conversation file metadata and operations", func(tx *sql.Tx) error {
		if err := addColumns(tx, "user_files", `details TEXT NOT NULL DEFAULT '{}'`); err != nil {
			return err
		}
		return execAll(tx, fileOperationsSchema)
	}},
	{22, "file grants", func(tx *sql.Tx) error {
		return execAll(tx, fileGrantsSchema)
	}},
}

// runMigrations applies every migration newer than the recorded schema version.
// Each migration runs in its own transaction and is recorded on success, so a
// failure leaves the database at a known version and aborts startup loudly.
func (s *SQLiteStore) runMigrations() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (
		version INTEGER PRIMARY KEY,
		description TEXT NOT NULL,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_version table: %w", err)
	}

	var current sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}

	for _, m := range sqliteMigrations {
		if current.Valid && int64(m.version) <= current.Int64 {
			continue
		}
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("migration %d (%s): begin: %w", m.version, m.desc, err)
		}
		if err := m.apply(tx); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d (%s) failed: %w", m.version, m.desc, err)
		}
		if _, err := tx.Exec(
			`INSERT INTO schema_version (version, description, applied_at) VALUES (?, ?, ?)`,
			m.version, m.desc, time.Now().Unix(),
		); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d (%s): record: %w", m.version, m.desc, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %d (%s): commit: %w", m.version, m.desc, err)
		}
		log.Log.Infof("store: applied migration %d: %s", m.version, m.desc)
	}
	return nil
}

// SchemaVersion returns the highest applied migration version (0 = base schema
// only). For diagnostics and the debug dashboard.
func (s *SQLiteStore) SchemaVersion() (int, error) {
	var current sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&current); err != nil {
		return 0, err
	}
	return int(current.Int64), nil
}

// Close closes the database connection
func (s *SQLiteStore) Close() error {
	return s.db.Close()
}

// getOrCreateLock returns the per-user mutex, creating it atomically on first
// use. Entries are never deleted, so the returned lock is always valid.
func (s *SQLiteStore) getOrCreateLock(userID string) *sync.Mutex {
	v, _ := s.userLock.LoadOrStore(userID, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// Get retrieves a session by ID. Numeric ids are unique per user; if more than
// one row shares sessionID, Get fails closed. Prefer GetUserSession when the
// owner is known.
func (s *SQLiteStore) Get(sessionID string) (*model.Session, error) {
	return s.getSession("", sessionID)
}

// GetUserSession retrieves a session owned by userID. This is the production
// lookup for per-user numeric SessionIDs.
func (s *SQLiteStore) GetUserSession(userID, sessionID string) (*model.Session, error) {
	return s.getSession(strings.TrimSpace(userID), sessionID)
}

func (s *SQLiteStore) getSession(userID, sessionID string) (*model.Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if userID == "" {
		if err := s.errIfAmbiguousLocked("sessions", "session_id", sessionID); err != nil {
			return nil, err
		}
	}

	var data string
	var createdAt, updatedAt int64
	var err error
	if userID != "" {
		err = s.db.QueryRow(
			"SELECT data, created_at, updated_at FROM sessions WHERE user_id = ? AND session_id = ?",
			userID, sessionID,
		).Scan(&data, &createdAt, &updatedAt)
	} else {
		err = s.db.QueryRow(
			"SELECT data, created_at, updated_at FROM sessions WHERE session_id = ?",
			sessionID,
		).Scan(&data, &createdAt, &updatedAt)
	}

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query session: %w", err)
	}

	session := &model.Session{}
	if err := json.Unmarshal([]byte(data), session); err != nil {
		return nil, fmt.Errorf("failed to unmarshal session: %w", err)
	}

	session.CreatedAt = time.Unix(createdAt, 0)
	session.UpdatedAt = time.Unix(updatedAt, 0)

	maxSeqID := s.getMaxSeqIDForUserSession(session.UserID, session.SessionID)
	if maxSeqID > session.MessageSeq {
		session.MessageSeq = maxSeqID
	}
	maxToolSeq := s.getMaxToolSeqForUserSession(session.UserID, session.SessionID)
	if maxToolSeq > session.ToolSeq {
		session.ToolSeq = maxToolSeq
	}

	return session, nil
}

// getMaxSeqIDForSession returns the maximum seq_id for a session.
// Used to restore MessageSeq counter correctly from database. Callers already
// hold s.mu.RLock; taking it again here can deadlock when a writer is queued,
// because sync.RWMutex blocks new readers once a writer is waiting.
func (s *SQLiteStore) getMaxSeqIDForSession(sessionID string) int {
	return s.getMaxSeqIDForUserSession("", sessionID)
}

func (s *SQLiteStore) getMaxSeqIDForUserSession(userID, sessionID string) int {
	var maxSeqID sql.NullInt64
	var err error
	if userID != "" {
		err = s.db.QueryRow(
			"SELECT MAX(seq_id) FROM messages WHERE user_id = ? AND session_id = ?",
			userID, sessionID,
		).Scan(&maxSeqID)
	} else {
		err = s.db.QueryRow(
			"SELECT MAX(seq_id) FROM messages WHERE session_id = ?",
			sessionID,
		).Scan(&maxSeqID)
	}
	if err != nil || !maxSeqID.Valid {
		return 0
	}
	return int(maxSeqID.Int64)
}

// getMaxToolSeqForSession returns the maximum tool sequence number for a
// session from tool_calls. Callers already hold s.mu.RLock; see
// getMaxSeqIDForSession for why this helper must not acquire it recursively.
func (s *SQLiteStore) getMaxToolSeqForSession(sessionID string) int {
	return s.getMaxToolSeqForUserSession("", sessionID)
}

func (s *SQLiteStore) getMaxToolSeqForUserSession(userID, sessionID string) int {
	var rows *sql.Rows
	var err error
	if userID != "" {
		rows, err = s.db.Query("SELECT tool_id FROM tool_calls WHERE user_id = ? AND session_id = ?", userID, sessionID)
	} else {
		rows, err = s.db.Query("SELECT tool_id FROM tool_calls WHERE session_id = ?", sessionID)
	}
	if err != nil {
		return 0
	}
	defer rows.Close()
	maxSeq := 0
	for rows.Next() {
		var toolID string
		if err := rows.Scan(&toolID); err != nil {
			continue
		}
		if seq := parseToolSeqFromToolID(toolID); seq > maxSeq {
			maxSeq = seq
		}
	}
	return maxSeq
}

// Put stores or updates a session
// For Core sessions, this ensures only one Core session exists per user
func (s *SQLiteStore) Put(session *model.Session) error {
	fillSessionIDs(session)
	if err := validateSession(session); err != nil {
		return err
	}

	// Ensure user exists when storing a session (otherwise user is never created on first session)
	if _, err := s.GetOrCreateUser(session.UserID); err != nil {
		return fmt.Errorf("ensure user for session: %w", err)
	}

	// For Core sessions, use PutCoreSession to ensure uniqueness
	if session.AgentType == model.AgentTypeCore {
		return s.PutCoreSession(session)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	session.UpdatedAt = time.Now()

	// Serialize session to JSON
	data, err := json.Marshal(session)
	if err != nil {
		return fmt.Errorf("failed to marshal session: %w", err)
	}

	createdAt := session.CreatedAt.Unix()
	updatedAt := session.UpdatedAt.Unix()

	sessionSeq := sessionSeqValue(session)

	// Use INSERT OR REPLACE for upsert behavior
	_, err = s.execWrite(
		`INSERT OR REPLACE INTO sessions (session_id, user_id, agent_type, session_seq, data, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		session.SessionID,
		session.UserID,
		string(session.AgentType),
		sessionSeq,
		string(data),
		createdAt,
		updatedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store session: %w", err)
	}

	return nil
}

// sessionSeqValue returns the per-user session number to persist.
func sessionSeqValue(session *model.Session) int {
	if session == nil {
		return 0
	}
	if session.Seq > 0 {
		return session.Seq
	}
	if n := model.SeqFromID(session.SessionID); n > 0 {
		session.Seq = n
		return n
	}
	return 0
}

// extractSessionSeq extracts the sequence number from a session ID.
// Numeric ids parse directly; deprecated `{user}-{type}-s{seq}` ids still work.
func extractSessionSeq(sessionID string) int {
	return model.SeqFromID(sessionID)
}

// Delete removes a session. Numeric ids that collide across users fail closed.
func (s *SQLiteStore) Delete(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.errIfAmbiguousLocked("sessions", "session_id", sessionID); err != nil {
		return err
	}

	_, err := s.execWrite("DELETE FROM sessions WHERE session_id = ?", sessionID)
	if err != nil {
		return fmt.Errorf("failed to delete session: %w", err)
	}

	auditDeletion("session", sessionID, "")
	return nil
}

// DeleteUserSession removes the session owned by userID. Numeric session ids
// are per-user, so this is the production delete.
func (s *SQLiteStore) DeleteUserSession(userID, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.execWrite("DELETE FROM sessions WHERE user_id = ? AND session_id = ?", userID, sessionID)
	if err != nil {
		return fmt.Errorf("failed to delete session: %w", err)
	}
	auditDeletion("session", sessionID, userID)
	return nil
}

// DeleteUserData deletes all Agentize data for a user (sessions, conversations,
// messages, tool calls, summarization logs, files, traces, workflows, schedules,
// reviews) and resets the kept user row: session pointers, ID counters, and
// cross-conversation context. Unbans the user.
func (s *SQLiteStore) DeleteUserData(userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Explicit serializable isolation: nothing (e.g. concurrent session
	// creation) may interleave with the delete and leave orphans behind.
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	for _, table := range []string{"file_operations", "file_counters"} {
		if _, err := tx.Exec("DELETE FROM "+table+" WHERE user_id = ?", userID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM file_grants WHERE owner_user_id = ? OR grantee_user_id = ?", userID, userID); err != nil {
		return err
	}
	// Delete in order (child tables first, then sessions, then update user).
	// summarization_logs / tool_calls / opened_files also match by session_id so
	// older rows with an empty user_id still go away.
	if _, err := tx.Exec("DELETE FROM messages WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("failed to delete messages: %w", err)
	}
	if _, err := tx.Exec(
		"DELETE FROM tool_calls WHERE user_id = ? OR ((user_id = '' OR user_id IS NULL) AND session_id IN (SELECT session_id FROM sessions WHERE user_id = ?))",
		userID, userID,
	); err != nil {
		return fmt.Errorf("failed to delete tool_calls: %w", err)
	}
	if _, err := tx.Exec(
		"DELETE FROM summarization_logs WHERE user_id = ? OR ((user_id = '' OR user_id IS NULL) AND session_id IN (SELECT session_id FROM sessions WHERE user_id = ?))",
		userID, userID,
	); err != nil {
		return fmt.Errorf("failed to delete summarization_logs: %w", err)
	}
	if _, err := tx.Exec(
		"DELETE FROM opened_files WHERE user_id = ? OR ((user_id = '' OR user_id IS NULL) AND session_id IN (SELECT session_id FROM sessions WHERE user_id = ?))",
		userID, userID,
	); err != nil {
		return fmt.Errorf("failed to delete opened_files: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM user_files WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("failed to delete user_files: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM route_traces WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("failed to delete route_traces: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM workflow_runs WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("failed to delete workflow_runs: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM reviews WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("failed to delete reviews: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM task_schedule_runs WHERE user_id = ? OR (
			(user_id = '' OR user_id IS NULL) AND schedule_id IN (SELECT schedule_id FROM task_schedules WHERE user_id = ?)
		)`,
		userID, userID,
	); err != nil {
		return fmt.Errorf("failed to delete task_schedule_runs: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM task_schedules WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("failed to delete task_schedules: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM conversations WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("failed to delete conversations: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM sessions WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("failed to delete sessions: %w", err)
	}

	// Keep the user row (identity) but wipe runtime + durable memory.
	var data string
	var createdAt, updatedAt int64
	scanErr := tx.QueryRow(
		"SELECT data, created_at, updated_at FROM users WHERE user_id = ?",
		userID,
	).Scan(&data, &createdAt, &updatedAt)
	if scanErr == nil {
		user := &model.User{}
		if json.Unmarshal([]byte(data), user) == nil {
			user.ResetAfterDataDelete()
			if userData, err := json.Marshal(user); err == nil {
				now := user.UpdatedAt.Unix()
				_, _ = tx.Exec(
					`INSERT OR REPLACE INTO users (user_id, data, created_at, updated_at) VALUES (?, ?, ?, ?)`,
					userID, string(userData), createdAt, now,
				)
			}
		}
	}
	// Ignore "user not found" - user might not exist yet

	if err := tx.Commit(); err != nil {
		return err
	}
	s.userNodes.Delete(userID)
	auditDeletion("user_data", userID, userID)
	return nil
}

// List returns all sessions for a user
func (s *SQLiteStore) List(userID string) ([]*model.Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		"SELECT data, created_at, updated_at FROM sessions WHERE user_id = ? ORDER BY updated_at DESC",
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query sessions: %w", err)
	}
	defer rows.Close()

	var sessions []*model.Session
	for rows.Next() {
		var data string
		var createdAt, updatedAt int64

		if err := rows.Scan(&data, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan session: %w", err)
		}

		session := &model.Session{}
		if err := json.Unmarshal([]byte(data), session); err != nil {
			return nil, fmt.Errorf("failed to unmarshal session: %w", err)
		}

		// Restore timestamps
		session.CreatedAt = time.Unix(createdAt, 0)
		session.UpdatedAt = time.Unix(updatedAt, 0)

		sessions = append(sessions, session)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating sessions: %w", err)
	}

	return sessions, nil
}

// GetNextSessionSeq returns the next session sequence for a user.
// All agent types share one per-user counter. agentType is ignored.
func (s *SQLiteStore) GetNextSessionSeq(userID string, agentType model.AgentType) (int, error) {
	_ = agentType
	s.mu.RLock()
	defer s.mu.RUnlock()

	var maxSeq sql.NullInt64
	err := s.db.QueryRow(
		"SELECT MAX(session_seq) FROM sessions WHERE user_id = ?",
		userID,
	).Scan(&maxSeq)
	if err != nil {
		return 0, fmt.Errorf("failed to get max session seq: %w", err)
	}

	if maxSeq.Valid {
		return int(maxSeq.Int64) + 1, nil
	}
	return 1, nil
}

// GetAllSessions returns all sessions grouped by userID
func (s *SQLiteStore) GetAllSessions() (map[string][]*model.Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		"SELECT data, created_at, updated_at FROM sessions ORDER BY updated_at DESC",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query all sessions: %w", err)
	}
	defer rows.Close()

	sessionsByUser := make(map[string][]*model.Session)
	for rows.Next() {
		var data string
		var createdAt, updatedAt int64

		if err := rows.Scan(&data, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan session: %w", err)
		}

		session := &model.Session{}
		if err := json.Unmarshal([]byte(data), session); err != nil {
			return nil, fmt.Errorf("failed to unmarshal session: %w", err)
		}

		// Restore timestamps
		session.CreatedAt = time.Unix(createdAt, 0)
		session.UpdatedAt = time.Unix(updatedAt, 0)

		sessionsByUser[session.UserID] = append(sessionsByUser[session.UserID], session)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating sessions: %w", err)
	}

	return sessionsByUser, nil
}

// GetCoreSession returns the Core session for a user
// For each user, there should be only one Core session
// If no Core session exists, it returns nil without error
func (s *SQLiteStore) GetCoreSession(userID string) (*model.Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var data string
	var createdAt, updatedAt int64

	err := s.db.QueryRow(
		"SELECT data, created_at, updated_at FROM sessions WHERE user_id = ? AND agent_type = ? LIMIT 1",
		userID,
		string(model.AgentTypeCore),
	).Scan(&data, &createdAt, &updatedAt)

	if err == sql.ErrNoRows {
		return nil, nil // No Core session found, return nil without error
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query core session: %w", err)
	}

	session := &model.Session{}
	if err := json.Unmarshal([]byte(data), session); err != nil {
		return nil, fmt.Errorf("failed to unmarshal session: %w", err)
	}

	// Restore timestamps
	session.CreatedAt = time.Unix(createdAt, 0)
	session.UpdatedAt = time.Unix(updatedAt, 0)

	// Restore seq counters from persisted rows so core-session ID generation never
	// reuses an ID. Mirrors Get() and the MongoDB backend for cross-store parity.
	if maxSeqID := s.getMaxSeqIDForSession(session.SessionID); maxSeqID > session.MessageSeq {
		session.MessageSeq = maxSeqID
	}
	if maxToolSeq := s.getMaxToolSeqForSession(session.SessionID); maxToolSeq > session.ToolSeq {
		session.ToolSeq = maxToolSeq
	}

	return session, nil
}

// PutCoreSession stores or updates a Core session for a user
// This ensures only one Core session exists per user by deleting any existing Core sessions first
func (s *SQLiteStore) PutCoreSession(session *model.Session) error {
	fillSessionIDs(session)
	if err := validateSession(session); err != nil {
		return err
	}
	if session.AgentType != model.AgentTypeCore {
		return fmt.Errorf("session must be of type Core")
	}

	// Ensure user exists when storing a session
	if _, err := s.GetOrCreateUser(session.UserID); err != nil {
		return fmt.Errorf("ensure user for core session: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Delete any existing Core sessions for this user
	_, err := s.db.Exec(
		"DELETE FROM sessions WHERE user_id = ? AND agent_type = ?",
		session.UserID,
		string(model.AgentTypeCore),
	)
	if err != nil {
		return fmt.Errorf("failed to delete existing core sessions: %w", err)
	}

	// Now store the new Core session
	session.UpdatedAt = time.Now()

	// Serialize session to JSON
	data, err := json.Marshal(session)
	if err != nil {
		return fmt.Errorf("failed to marshal session: %w", err)
	}

	createdAt := session.CreatedAt.Unix()
	updatedAt := session.UpdatedAt.Unix()

	sessionSeq := sessionSeqValue(session)

	// Use INSERT OR REPLACE to handle case where session_id might already exist
	// (e.g., from a previous session with different agent_type)
	_, err = s.db.Exec(
		`INSERT OR REPLACE INTO sessions (session_id, user_id, agent_type, session_seq, data, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		session.SessionID,
		session.UserID,
		string(session.AgentType),
		sessionSeq,
		string(data),
		createdAt,
		updatedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store core session: %w", err)
	}

	return nil
}

// AddVisitedNode adds a visited node for a user
// This tracks nodes at user level, across all sessions
func (s *SQLiteStore) AddVisitedNode(userID string, nodeDigest *model.NodeDigest) {
	if nodeDigest == nil {
		return
	}

	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	if userNodes, ok := s.userNodes.Load(userID); ok {
		un := userNodes.(*UserNodes)
		if un.VisitedNodes == nil {
			un.VisitedNodes = make(map[string]*model.NodeDigest)
		}
		un.VisitedNodes[nodeDigest.Path] = nodeDigest
		un.LastActivity = time.Now()
		s.userNodes.Store(userID, un)
	} else {
		un := &UserNodes{
			VisitedNodes: map[string]*model.NodeDigest{
				nodeDigest.Path: nodeDigest,
			},
			LastActivity: time.Now(),
		}
		s.userNodes.Store(userID, un)
	}
}

// GetVisitedNodes returns all visited nodes for a user
func (s *SQLiteStore) GetVisitedNodes(userID string) map[string]*model.NodeDigest {
	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	if userNodes, ok := s.userNodes.Load(userID); ok {
		un := userNodes.(*UserNodes)
		// Return a copy to prevent external modification
		result := make(map[string]*model.NodeDigest)
		for k, v := range un.VisitedNodes {
			// Create a copy of NodeDigest
			digestCopy := *v
			result[k] = &digestCopy
		}
		return result
	}
	return make(map[string]*model.NodeDigest)
}

// GetVisitedNodePaths returns a list of visited node paths for a user
func (s *SQLiteStore) GetVisitedNodePaths(userID string) []string {
	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	if userNodes, ok := s.userNodes.Load(userID); ok {
		un := userNodes.(*UserNodes)
		paths := make([]string, 0, len(un.VisitedNodes))
		for path := range un.VisitedNodes {
			paths = append(paths, path)
		}
		return paths
	}
	return []string{}
}

// HasVisitedNode checks if a user has visited a specific node
func (s *SQLiteStore) HasVisitedNode(userID string, nodePath string) bool {
	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	if userNodes, ok := s.userNodes.Load(userID); ok {
		un := userNodes.(*UserNodes)
		_, exists := un.VisitedNodes[nodePath]
		return exists
	}
	return false
}

// ClearVisitedNodes clears all visited nodes for a user
func (s *SQLiteStore) ClearVisitedNodes(userID string) {
	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	s.userNodes.Delete(userID)
}

// NewSQLiteStoreFromFile creates a new SQLite session store from a file path
// This is a convenience function that creates the store and handles errors
// Example: store, err := NewSQLiteStoreFromFile("./data/sessions.db")
func NewSQLiteStoreFromFile(dbPath string) (model.SessionStore, error) {
	return NewSQLiteStore(dbPath)
}

// GetUser retrieves a user by ID
func (s *SQLiteStore) GetUser(userID string) (*model.User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var data string
	var createdAt, updatedAt int64

	err := s.db.QueryRow(
		"SELECT data, created_at, updated_at FROM users WHERE user_id = ?",
		userID,
	).Scan(&data, &createdAt, &updatedAt)

	if err == sql.ErrNoRows {
		return nil, nil // User not found, return nil without error
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query user: %w", err)
	}

	user := &model.User{}
	if err := json.Unmarshal([]byte(data), user); err != nil {
		return nil, fmt.Errorf("failed to unmarshal user: %w", err)
	}

	// Restore timestamps
	user.CreatedAt = time.Unix(createdAt, 0)
	user.UpdatedAt = time.Unix(updatedAt, 0)

	// Initialize ActiveSessionIDs if nil (backward compatibility for old users)
	if user.ActiveSessionIDs == nil {
		user.ActiveSessionIDs = make(map[model.AgentType]string)
	}

	// Initialize SessionSeqs if nil (backward compatibility for old users)
	if user.SessionSeqs == nil {
		user.SessionSeqs = make(map[model.AgentType]int)
	}

	return user, nil
}

// PutUser stores or updates a user
func (s *SQLiteStore) PutUser(user *model.User) error {
	if err := validateUser(user); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	user.UpdatedAt = time.Now()

	// Serialize user to JSON
	data, err := json.Marshal(user)
	if err != nil {
		return fmt.Errorf("failed to marshal user: %w", err)
	}

	createdAt := user.CreatedAt.Unix()
	updatedAt := user.UpdatedAt.Unix()

	// Use INSERT OR REPLACE for upsert behavior
	_, err = s.db.Exec(
		`INSERT OR REPLACE INTO users (user_id, data, created_at, updated_at)
		 VALUES (?, ?, ?, ?)`,
		user.UserID,
		string(data),
		createdAt,
		updatedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store user: %w", err)
	}

	return nil
}

// GetOrCreateUser gets an existing user or creates a new one
func (s *SQLiteStore) GetOrCreateUser(userID string) (*model.User, error) {
	user, err := s.GetUser(userID)
	if err != nil {
		return nil, err
	}
	if user != nil {
		needsSave := false

		// Compute SessionSeqs from existing sessions if empty (backward compatibility)
		if len(user.SessionSeqs) == 0 {
			if err := s.computeSessionSeqs(user); err == nil && len(user.SessionSeqs) > 0 {
				needsSave = true
			}
		}

		// Compute ActiveSessionIDs from existing sessions if empty (backward compatibility)
		if len(user.ActiveSessionIDs) == 0 {
			if err := s.computeActiveSessionIDs(user); err == nil && len(user.ActiveSessionIDs) > 0 {
				needsSave = true
			}
		}

		// Save user if any backward compatibility computation was done. The
		// backfill is logged so a buggy computation can be traced instead of
		// silently poisoning the record.
		if needsSave {
			log.Log.Infof("store: backfilled SessionSeqs/ActiveSessionIDs for user %s (seqs=%v, active=%v)",
				user.UserID, user.SessionSeqs, user.ActiveSessionIDs)
			if err := s.PutUser(user); err != nil {
				log.Log.Warnf("store: failed to persist backfilled user %s: %v", user.UserID, err)
			}
		}

		return user, nil
	}

	// Create new user
	user = model.NewUser(userID)
	if err := s.PutUser(user); err != nil {
		return nil, err
	}

	return user, nil
}

// computeSessionSeqs computes SessionSeqs from existing sessions for backward compatibility
// This is called when a user has no SessionSeqs (old user migrating to new format)
// Uses MAX(session_seq) to handle cases where sessions have been deleted
func (s *SQLiteStore) computeSessionSeqs(user *model.User) error {
	if user == nil {
		return nil
	}

	var max sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(session_seq) FROM sessions WHERE user_id = ?`, user.UserID).Scan(&max); err != nil {
		return fmt.Errorf("failed to query max session seq: %w", err)
	}
	if max.Valid {
		user.SessionSeq = int(max.Int64)
	}
	return nil
}

// computeActiveSessionIDs computes ActiveSessionIDs from existing sessions for backward compatibility
// This is called when a user has no ActiveSessionIDs (old user migrating to new format)
// For each agent type, it selects the most recently updated session as the active session
func (s *SQLiteStore) computeActiveSessionIDs(user *model.User) error {
	if user == nil {
		return nil
	}

	// Get all sessions for this user
	sessions, err := s.List(user.UserID)
	if err != nil {
		return err
	}

	// Find the most recent session for each agent type
	latestByType := make(map[model.AgentType]*model.Session)
	for _, session := range sessions {
		if session.AgentType == "" {
			continue
		}
		existing := latestByType[session.AgentType]
		if existing == nil || session.UpdatedAt.After(existing.UpdatedAt) {
			latestByType[session.AgentType] = session
		}
	}

	// Update user's ActiveSessionIDs
	if user.ActiveSessionIDs == nil {
		user.ActiveSessionIDs = make(map[model.AgentType]string)
	}
	for agentType, session := range latestByType {
		user.ActiveSessionIDs[agentType] = session.SessionID
	}

	return nil
}

// checkMessageQuota enforces MaxMessagesPerSession (when configured) for n new
// messages in sessionID. Callers must hold s.mu.
func (s *SQLiteStore) checkMessageQuota(userID, sessionID string, n int) error {
	if s.quotas.MaxMessagesPerSession <= 0 {
		return nil
	}
	var count int
	var err error
	if strings.TrimSpace(userID) != "" {
		err = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE user_id = ? AND session_id = ?`, userID, sessionID).Scan(&count)
	} else {
		if err := s.errIfAmbiguousLocked("messages", "session_id", sessionID); err != nil {
			return err
		}
		err = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&count)
	}
	if err != nil {
		return fmt.Errorf("failed to count messages for quota: %w", err)
	}
	if count+n > s.quotas.MaxMessagesPerSession {
		return fmt.Errorf("%w: session %s has %d messages (max %d)",
			ErrQuotaExceeded, sessionID, count, s.quotas.MaxMessagesPerSession)
	}
	return nil
}

// messageInsertArgs flattens a message into the columns of the messages table.
func messageInsertArgs(message *model.Message) []interface{} {
	hasToolCalls := 0
	if message.HasToolCalls {
		hasToolCalls = 1
	}
	return []interface{}{
		message.MessageID,
		message.SeqID,
		message.UserID,
		message.SessionID,
		message.Role,
		message.Content,
		message.Model,
		string(message.AgentType),
		string(message.ContentType),
		message.PromptTokens,
		message.CompletionTokens,
		message.TotalTokens,
		message.RequestModel,
		message.MaxTokens,
		message.Temperature,
		hasToolCalls,
		message.FinishReason,
		message.CreatedAt.Unix(),
		messageMetadataJSON(message),
	}
}

func messageMetadataJSON(message *model.Message) string {
	if message == nil || len(message.Metadata) == 0 {
		return ""
	}
	raw, err := json.Marshal(message.Metadata)
	if err != nil {
		return ""
	}
	return string(raw)
}

const messageInsertSQL = `INSERT OR REPLACE INTO messages (
		message_id, seq_id, user_id, session_id, role, content, model,
		agent_type, content_type,
		prompt_tokens, completion_tokens, total_tokens,
		request_model, max_tokens, temperature, has_tool_calls, finish_reason, created_at, metadata
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// PutMessage stores a message in the database
func (s *SQLiteStore) PutMessage(message *model.Message) error {
	fillMessageIDs(message)
	if err := validateMessage(message); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Replacing a durable status/tool message is an edit, not a new message. It
	// must remain possible when the session has reached its message quota.
	var exists int
	if err := s.db.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM messages WHERE user_id = ? AND session_id = ? AND message_id = ?)`,
		message.UserID, message.SessionID, message.MessageID,
	).Scan(&exists); err != nil {
		return fmt.Errorf("failed to check existing message: %w", err)
	}
	if exists == 0 {
		if err := s.checkMessageQuota(message.UserID, message.SessionID, 1); err != nil {
			return err
		}
	}

	if _, err := s.execWrite(messageInsertSQL, messageInsertArgs(message)...); err != nil {
		return fmt.Errorf("failed to store message: %w", err)
	}
	return nil
}

// PutMessages stores a batch of messages in one transaction (a single fsync
// instead of O(N) round trips). All-or-nothing: any invalid message or write
// error rolls the whole batch back.
func (s *SQLiteStore) PutMessages(messages []*model.Message) error {
	if len(messages) == 0 {
		return nil
	}
	for _, m := range messages {
		fillMessageIDs(m)
		if err := validateMessage(m); err != nil {
			return err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.quotas.MaxMessagesPerSession > 0 {
		type quotaKey struct{ userID, sessionID string }
		perSession := make(map[quotaKey]int)
		for _, m := range messages {
			perSession[quotaKey{m.UserID, m.SessionID}]++
		}
		for key, n := range perSession {
			if err := s.checkMessageQuota(key.userID, key.sessionID, n); err != nil {
				return err
			}
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(messageInsertSQL)
	if err != nil {
		return fmt.Errorf("failed to prepare insert: %w", err)
	}
	defer stmt.Close()

	for _, m := range messages {
		if _, err := stmt.Exec(messageInsertArgs(m)...); err != nil {
			return fmt.Errorf("failed to store message %s: %w", m.MessageID, err)
		}
	}
	return tx.Commit()
}

const messageSelectColumns = `message_id, seq_id, user_id, session_id, role, content, model,
			agent_type, content_type,
			prompt_tokens, completion_tokens, total_tokens,
			request_model, max_tokens, temperature, has_tool_calls, finish_reason, created_at, metadata`

// scanMessages decodes message rows produced by a messageSelectColumns query.
func scanMessages(rows *sql.Rows) ([]*model.Message, error) {
	var messages []*model.Message
	for rows.Next() {
		msg := &model.Message{}
		var createdAt int64
		var hasToolCallsInt int
		var agentType, contentType string
		var metadataJSON sql.NullString

		err := rows.Scan(
			&msg.MessageID,
			&msg.SeqID,
			&msg.UserID,
			&msg.SessionID,
			&msg.Role,
			&msg.Content,
			&msg.Model,
			&agentType,
			&contentType,
			&msg.PromptTokens,
			&msg.CompletionTokens,
			&msg.TotalTokens,
			&msg.RequestModel,
			&msg.MaxTokens,
			&msg.Temperature,
			&hasToolCallsInt,
			&msg.FinishReason,
			&createdAt,
			&metadataJSON,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan message: %w", err)
		}

		msg.AgentType = model.AgentType(agentType)
		msg.ContentType = model.ContentType(contentType)
		msg.HasToolCalls = hasToolCallsInt != 0
		msg.CreatedAt = time.Unix(createdAt, 0)
		if raw := strings.TrimSpace(metadataJSON.String); raw != "" {
			var meta map[string]any
			if err := json.Unmarshal([]byte(raw), &meta); err == nil {
				msg.Metadata = meta
			}
		}
		msg.HydrateUsageMeta()
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating messages: %w", err)
	}
	return messages, nil
}

// messagesPageSize is the internal page size GetMessagesBySession uses so a
// huge session never sits in one unbounded result set on the database side.
const messagesPageSize = 1000

// GetMessagesBySessionPage returns one page of a session's messages, newest
// first (the same ordering as GetMessagesBySession). limit <= 0 defaults to
// messagesPageSize; offset < 0 is treated as 0.
func (s *SQLiteStore) GetMessagesBySessionPage(sessionID string, limit, offset int) ([]*model.Message, error) {
	return s.GetUserMessagesBySessionPage("", sessionID, limit, offset)
}

func (s *SQLiteStore) getMessagesBySessionPageLocked(userID, sessionID string, limit, offset int) ([]*model.Message, error) {
	if limit <= 0 {
		limit = messagesPageSize
	}
	if offset < 0 {
		offset = 0
	}
	var rows *sql.Rows
	var err error
	if userID != "" {
		rows, err = s.db.Query(
			`SELECT `+messageSelectColumns+`
			FROM messages WHERE user_id = ? AND session_id = ? ORDER BY created_at DESC, seq_id DESC LIMIT ? OFFSET ?`,
			userID, sessionID, limit, offset,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT `+messageSelectColumns+`
			FROM messages WHERE session_id = ? ORDER BY created_at DESC, seq_id DESC LIMIT ? OFFSET ?`,
			sessionID, limit, offset,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query messages: %w", err)
	}
	defer rows.Close()
	return scanMessages(rows)
}

// GetMessagesBySession returns all messages for a session, newest first. It is
// implemented via pages internally; prefer GetMessagesBySessionPage for
// sessions that can grow without bound.
func (s *SQLiteStore) GetMessagesBySession(sessionID string) ([]*model.Message, error) {
	return s.GetUserMessagesBySession("", sessionID)
}

// GetMessagesByUser returns all messages for a user
func (s *SQLiteStore) GetMessagesByUser(userID string) ([]*model.Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT `+messageSelectColumns+`
		FROM messages WHERE user_id = ? ORDER BY created_at DESC`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query messages: %w", err)
	}
	defer rows.Close()
	return scanMessages(rows)
}

// AddOpenedFile records that a file was opened in a session
func (s *SQLiteStore) AddOpenedFile(openedFile *model.OpenedFile) error {
	fillOpenedFileIDs(openedFile)
	if err := validateOpenedFile(openedFile); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	openedAt := openedFile.OpenedAt.Unix()
	var closedAt int64
	if !openedFile.ClosedAt.IsZero() {
		closedAt = openedFile.ClosedAt.Unix()
	}

	isOpen := 0
	if openedFile.IsOpen {
		isOpen = 1
	}

	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO opened_files (
			file_id, session_id, user_id, file_path, file_name, opened_at, closed_at, is_open
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		openedFile.FileID,
		openedFile.SessionID,
		openedFile.UserID,
		openedFile.FilePath,
		openedFile.FileName,
		openedAt,
		closedAt,
		isOpen,
	)

	if err != nil {
		return fmt.Errorf("failed to store opened file: %w", err)
	}

	return nil
}

// CloseOpenedFile marks a file as closed for one owner.
func (s *SQLiteStore) CloseOpenedFile(userID, sessionID, filePath string) error {
	if err := requireOwnerID("opened file", userID, sessionID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	closedAt := time.Now().Unix()
	_, err := s.db.Exec(
		`UPDATE opened_files
		 SET is_open = 0, closed_at = ?
		 WHERE user_id = ? AND session_id = ? AND file_path = ? AND is_open = 1`,
		closedAt,
		userID,
		sessionID,
		filePath,
	)
	if err != nil {
		return fmt.Errorf("failed to close opened file: %w", err)
	}
	return nil
}

// GetOpenedFilesBySession returns opened files for a session id. Numeric ids
// that collide across users fail closed.
func (s *SQLiteStore) GetOpenedFilesBySession(sessionID string) ([]*model.OpenedFile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.errIfAmbiguousLocked("opened_files", "session_id", sessionID); err != nil {
		return nil, err
	}
	return s.queryOpenedFilesLocked("", sessionID, false)
}

// GetUserOpenedFilesBySession returns opened files for one owner's session.
func (s *SQLiteStore) GetUserOpenedFilesBySession(userID, sessionID string) ([]*model.OpenedFile, error) {
	if err := requireOwnerID("opened file", userID, sessionID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queryOpenedFilesLocked(userID, sessionID, false)
}

// GetCurrentlyOpenedFilesBySession returns still-open files for one owner.
func (s *SQLiteStore) GetCurrentlyOpenedFilesBySession(userID, sessionID string) ([]*model.OpenedFile, error) {
	if err := requireOwnerID("opened file", userID, sessionID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queryOpenedFilesLocked(userID, sessionID, true)
}

func (s *SQLiteStore) queryOpenedFilesLocked(userID, sessionID string, onlyOpen bool) ([]*model.OpenedFile, error) {
	query := `SELECT file_id, session_id, user_id, file_path, file_name, opened_at, closed_at, is_open
		FROM opened_files WHERE session_id = ?`
	args := []interface{}{sessionID}
	if userID != "" {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	if onlyOpen {
		query += ` AND is_open = 1`
	}
	query += ` ORDER BY opened_at ASC`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query opened files: %w", err)
	}
	defer rows.Close()
	return scanOpenedFiles(rows)
}

// GetAllUsers returns all users
func (s *SQLiteStore) GetAllUsers() ([]*model.User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		"SELECT data, created_at, updated_at FROM users ORDER BY created_at DESC",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query users: %w", err)
	}
	defer rows.Close()

	var users []*model.User
	for rows.Next() {
		var data string
		var createdAt, updatedAt int64

		if err := rows.Scan(&data, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan user: %w", err)
		}

		user := &model.User{}
		if err := json.Unmarshal([]byte(data), user); err != nil {
			return nil, fmt.Errorf("failed to unmarshal user: %w", err)
		}

		// Restore timestamps
		user.CreatedAt = time.Unix(createdAt, 0)
		user.UpdatedAt = time.Unix(updatedAt, 0)

		users = append(users, user)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating users: %w", err)
	}

	return users, nil
}

// GetAllMessages returns all messages
func (s *SQLiteStore) GetAllMessages() ([]*model.Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT ` + messageSelectColumns + `
		FROM messages ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query messages: %w", err)
	}
	defer rows.Close()
	return scanMessages(rows)
}

// GetAllOpenedFiles returns all opened files
func (s *SQLiteStore) GetAllOpenedFiles() ([]*model.OpenedFile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT file_id, session_id, user_id, file_path, file_name, opened_at, closed_at, is_open
		FROM opened_files ORDER BY opened_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query opened files: %w", err)
	}
	defer rows.Close()

	var files []*model.OpenedFile
	for rows.Next() {
		f := &model.OpenedFile{}
		var openedAt, closedAt int64
		var isOpenInt int

		err := rows.Scan(
			&f.FileID,
			&f.SessionID,
			&f.UserID,
			&f.FilePath,
			&f.FileName,
			&openedAt,
			&closedAt,
			&isOpenInt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan opened file: %w", err)
		}

		f.OpenedAt = time.Unix(openedAt, 0)
		if closedAt > 0 {
			f.ClosedAt = time.Unix(closedAt, 0)
		}
		f.IsOpen = isOpenInt != 0
		files = append(files, f)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating opened files: %w", err)
	}

	return files, nil
}

// GetOpenedFilesByUser returns opened files for a user sorted by OpenedAt (newest first).
func (s *SQLiteStore) GetOpenedFilesByUser(userID string) ([]*model.OpenedFile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT file_id, session_id, user_id, file_path, file_name, opened_at, closed_at, is_open
		FROM opened_files WHERE user_id = ? ORDER BY opened_at DESC`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query opened files by user: %w", err)
	}
	defer rows.Close()

	var files []*model.OpenedFile
	for rows.Next() {
		f := &model.OpenedFile{}
		var openedAt, closedAt int64
		var isOpenInt int

		err := rows.Scan(
			&f.FileID,
			&f.SessionID,
			&f.UserID,
			&f.FilePath,
			&f.FileName,
			&openedAt,
			&closedAt,
			&isOpenInt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan opened file: %w", err)
		}

		f.OpenedAt = time.Unix(openedAt, 0)
		if closedAt > 0 {
			f.ClosedAt = time.Unix(closedAt, 0)
		}
		f.IsOpen = isOpenInt != 0
		files = append(files, f)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating opened files: %w", err)
	}

	return files, nil
}

// PutUserFile inserts or updates a user file record.
func (s *SQLiteStore) PutUserFile(f *model.UserFile) error {
	fillUserFileIDs(f)
	if err := validateUserFile(f); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.checkUserFileQuota(f); err != nil {
		return err
	}

	_, err := s.execWrite(
		`INSERT OR REPLACE INTO user_files (
			file_id, user_id, session_id, name, mime_type, size, storage_key, source, parent_file_id, summary, created_at, details
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.FileID,
		f.UserID,
		f.SessionID,
		f.Name,
		f.MIMEType,
		f.Size,
		f.StorageKey,
		string(f.Source),
		f.ParentFileID,
		f.Summary,
		f.CreatedAt.Unix(),
		fileDetailsJSON(f.Details),
	)
	if err != nil {
		return fmt.Errorf("failed to store user file: %w", err)
	}
	return nil
}

// scanUserFile scans a single user_files row into a model.UserFile.
func scanUserFile(scanner interface {
	Scan(dest ...interface{}) error
}) (*model.UserFile, error) {
	f := &model.UserFile{}
	var source, details string
	var createdAt int64
	err := scanner.Scan(
		&f.FileID,
		&f.UserID,
		&f.SessionID,
		&f.Name,
		&f.MIMEType,
		&f.Size,
		&f.StorageKey,
		&source,
		&f.ParentFileID,
		&f.Summary,
		&createdAt,
		&details,
	)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(details), &f.Details); err != nil {
		return nil, err
	}
	f.Source = model.FileSource(source)
	f.CreatedAt = time.Unix(createdAt, 0)
	return f, nil
}

const userFileColumns = `file_id, user_id, session_id, name, mime_type, size, storage_key, source, parent_file_id, summary, created_at, details`

// GetUserFile returns a single user file by ID, or nil if not found.
func (s *SQLiteStore) GetUserFile(fileID string) (*model.UserFile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if err := s.errIfAmbiguousLocked("user_files", "file_id", fileID); err != nil {
		return nil, err
	}

	row := s.db.QueryRow(
		`SELECT `+userFileColumns+` FROM user_files WHERE file_id = ?`,
		fileID,
	)
	f, err := scanUserFile(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query user file: %w", err)
	}
	return f, nil
}

// queryUserFiles runs a user_files query and scans all rows.
func (s *SQLiteStore) queryUserFiles(query string, args ...interface{}) ([]*model.UserFile, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query user files: %w", err)
	}
	defer rows.Close()

	var files []*model.UserFile
	for rows.Next() {
		f, err := scanUserFile(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan user file: %w", err)
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating user files: %w", err)
	}
	return files, nil
}

// GetUserFilesByUser returns all files for a user, newest first.
func (s *SQLiteStore) GetUserFilesByUser(userID string) ([]*model.UserFile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queryUserFiles(
		`SELECT `+userFileColumns+` FROM user_files WHERE user_id = ? ORDER BY created_at DESC`,
		userID,
	)
}

// GetUserFilesBySession returns all files for a session, newest first.
func (s *SQLiteStore) GetUserFilesBySession(sessionID string) ([]*model.UserFile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.errIfAmbiguousLocked("user_files", "session_id", sessionID); err != nil {
		return nil, err
	}
	return s.queryUserFiles(
		`SELECT `+userFileColumns+` FROM user_files WHERE session_id = ? ORDER BY created_at DESC`,
		sessionID,
	)
}

// GetAllUserFiles returns all user files, newest first.
func (s *SQLiteStore) GetAllUserFiles() ([]*model.UserFile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queryUserFiles(
		`SELECT ` + userFileColumns + ` FROM user_files ORDER BY created_at DESC`,
	)
}

// checkUserFileQuota enforces per-user file-count and byte quotas (when
// configured) for a new/updated file record. Callers must hold s.mu. Updates to
// an existing file_id don't count as a new file.
func (s *SQLiteStore) checkUserFileQuota(f *model.UserFile) error {
	if s.quotas.MaxUserFilesPerUser <= 0 && s.quotas.MaxFileBytesPerUser <= 0 {
		return nil
	}
	var count int
	var bytes sql.NullInt64
	var existing int
	err := s.db.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(size), 0),
			COALESCE(SUM(CASE WHEN file_id = ? THEN 1 ELSE 0 END), 0)
		 FROM user_files WHERE user_id = ?`,
		f.FileID, f.UserID,
	).Scan(&count, &bytes, &existing)
	if err != nil {
		return fmt.Errorf("failed to count user files for quota: %w", err)
	}
	if s.quotas.MaxUserFilesPerUser > 0 && existing == 0 && count+1 > s.quotas.MaxUserFilesPerUser {
		return fmt.Errorf("%w: user %s has %d files (max %d)",
			ErrQuotaExceeded, f.UserID, count, s.quotas.MaxUserFilesPerUser)
	}
	if s.quotas.MaxFileBytesPerUser > 0 && bytes.Int64+f.Size > s.quotas.MaxFileBytesPerUser {
		return fmt.Errorf("%w: user %s would exceed %d bytes of files",
			ErrQuotaExceeded, f.UserID, s.quotas.MaxFileBytesPerUser)
	}
	return nil
}

// DeleteUserFile removes a user file metadata record by ID.
func (s *SQLiteStore) DeleteUserFile(fileID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.errIfAmbiguousLocked("user_files", "file_id", fileID); err != nil {
		return err
	}
	if _, err := s.execWrite("DELETE FROM user_files WHERE file_id = ?", fileID); err != nil {
		return fmt.Errorf("failed to delete user file: %w", err)
	}
	auditDeletion("user_file", fileID, "")
	return nil
}

// DeleteUserFileForUser removes the file owned by userID.
func (s *SQLiteStore) DeleteUserFileForUser(userID, fileID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.execWrite("DELETE FROM user_files WHERE user_id = ? AND file_id = ?", userID, fileID); err != nil {
		return fmt.Errorf("failed to delete user file: %w", err)
	}
	if _, err := s.execWrite("UPDATE file_grants SET revoked_at=? WHERE owner_user_id=? AND file_id=? AND revoked_at=0", time.Now().Unix(), userID, fileID); err != nil {
		return fmt.Errorf("failed to revoke file grants: %w", err)
	}
	auditDeletion("user_file", fileID, userID)
	return nil
}

// GetSession is an alias for Get to match DebugStore interface
func (s *SQLiteStore) GetSession(sessionID string) (*model.Session, error) {
	return s.Get(sessionID)
}

// PutToolCall stores a tool call in the database
func (s *SQLiteStore) PutToolCall(toolCall *model.ToolCall) error {
	fillToolCallIDs(toolCall)
	if err := validateToolCall(toolCall); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	createdAt := toolCall.CreatedAt.Unix()
	updatedAt := toolCall.UpdatedAt.Unix()

	status := toolCall.Status
	if status == "" {
		status = model.ToolCallStatusPending
	}
	displayLabel := toolCall.DisplayLabel
	// Use INSERT OR REPLACE for upsert behavior
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO tool_calls (
			tool_call_id, tool_id, message_id, user_message_id, session_id, user_id, agent_type, function_name, display_label, arguments, response, response_length, duration_ms, status, error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		toolCall.ToolCallID,
		toolCall.ToolID,
		toolCall.MessageID,
		toolCall.UserMessageID,
		toolCall.SessionID,
		toolCall.UserID,
		string(toolCall.AgentType),
		toolCall.FunctionName,
		displayLabel,
		toolCall.Arguments,
		toolCall.Response,
		toolCall.ResponseLength,
		toolCall.DurationMs,
		status,
		toolCall.Error,
		createdAt,
		updatedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store tool call: %w", err)
	}

	return nil
}

// UpdateToolCallResponse updates the response for a tool call by ToolID and calculates duration.
// When execErr != nil, sets status='failed' and error=execErr.Error().
func (s *SQLiteStore) UpdateToolCallResponse(toolID string, response string, execErr error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.errIfAmbiguousLocked("tool_calls", "tool_id", toolID); err != nil {
		return err
	}
	return s.updateToolCallResponseLocked("", "", "", toolID, response, execErr)
}

func (s *SQLiteStore) UpdateUserToolCallResponse(userID, sessionID, toolID string, response string, execErr error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateToolCallResponseLocked(userID, sessionID, "", toolID, response, execErr)
}

func (s *SQLiteStore) UpdateMessageToolCallResponse(userID, sessionID, messageID, toolID string, response string, execErr error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateToolCallResponseLocked(userID, sessionID, messageID, toolID, response, execErr)
}

func (s *SQLiteStore) updateToolCallResponseLocked(userID, sessionID, messageID, toolID, response string, execErr error) error {
	now := time.Now()
	updatedAt := now.Unix()
	responseLength := utf8.RuneCountInString(response)

	status := model.ToolCallStatusSuccess
	errorMsg := ""
	if execErr != nil {
		status = model.ToolCallStatusFailed
		errorMsg = execErr.Error()
	}

	userID = strings.TrimSpace(userID)
	sessionID = strings.TrimSpace(sessionID)
	messageID = strings.TrimSpace(messageID)

	var createdAtUnix int64
	var err error
	switch {
	case userID != "" && messageID != "":
		err = s.db.QueryRow(
			"SELECT created_at FROM tool_calls WHERE user_id = ? AND session_id = ? AND message_id = ? AND tool_id = ?",
			userID, sessionID, messageID, toolID,
		).Scan(&createdAtUnix)
	case userID != "":
		err = s.db.QueryRow(
			"SELECT created_at FROM tool_calls WHERE user_id = ? AND session_id = ? AND tool_id = ?",
			userID, sessionID, toolID,
		).Scan(&createdAtUnix)
	default:
		err = s.db.QueryRow(
			"SELECT created_at FROM tool_calls WHERE tool_id = ?",
			toolID,
		).Scan(&createdAtUnix)
	}

	var durationMs int64
	if err == nil {
		createdAt := time.Unix(createdAtUnix, 0)
		durationMs = now.Sub(createdAt).Milliseconds()
	}

	switch {
	case userID != "" && messageID != "":
		_, err = s.db.Exec(
			`UPDATE tool_calls
			 SET response = ?, response_length = ?, duration_ms = ?, status = ?, error = ?, updated_at = ?
			 WHERE user_id = ? AND session_id = ? AND message_id = ? AND tool_id = ?`,
			response, responseLength, durationMs, status, errorMsg, updatedAt,
			userID, sessionID, messageID, toolID,
		)
	case userID != "":
		_, err = s.db.Exec(
			`UPDATE tool_calls
			 SET response = ?, response_length = ?, duration_ms = ?, status = ?, error = ?, updated_at = ?
			 WHERE user_id = ? AND session_id = ? AND tool_id = ?`,
			response, responseLength, durationMs, status, errorMsg, updatedAt,
			userID, sessionID, toolID,
		)
	default:
		_, err = s.db.Exec(
			`UPDATE tool_calls
			 SET response = ?, response_length = ?, duration_ms = ?, status = ?, error = ?, updated_at = ?
			 WHERE tool_id = ?`,
			response, responseLength, durationMs, status, errorMsg, updatedAt, toolID,
		)
	}
	if err != nil {
		return fmt.Errorf("failed to update tool call response: %w", err)
	}
	return nil
}

// GetToolCallsBySession returns all tool calls for a session.
//
// Deprecated: numeric session ids are per-user. Use GetUserToolCallsBySession.
func (s *SQLiteStore) GetToolCallsBySession(sessionID string) ([]*model.ToolCall, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.errIfAmbiguousLocked("tool_calls", "session_id", sessionID); err != nil {
		return nil, err
	}
	return s.queryToolCallsLocked(`SELECT tool_call_id, tool_id, message_id, COALESCE(user_message_id,'') as user_message_id, session_id, user_id, agent_type, function_name, COALESCE(display_label,'') as display_label, arguments, response, response_length, duration_ms, status, error, created_at, updated_at
		FROM tool_calls WHERE session_id = ? ORDER BY created_at DESC`, sessionID)
}

func (s *SQLiteStore) GetUserToolCallsBySession(userID, sessionID string) ([]*model.ToolCall, error) {
	if strings.TrimSpace(userID) == "" {
		return s.GetToolCallsBySession(sessionID)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queryToolCallsLocked(`SELECT tool_call_id, tool_id, message_id, COALESCE(user_message_id,'') as user_message_id, session_id, user_id, agent_type, function_name, COALESCE(display_label,'') as display_label, arguments, response, response_length, duration_ms, status, error, created_at, updated_at
		FROM tool_calls WHERE user_id = ? AND session_id = ? ORDER BY created_at DESC`, userID, sessionID)
}

func (s *SQLiteStore) queryToolCallsLocked(query string, args ...any) ([]*model.ToolCall, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query tool calls: %w", err)
	}
	defer rows.Close()

	var toolCalls []*model.ToolCall
	for rows.Next() {
		tc := &model.ToolCall{}
		var createdAt, updatedAt int64
		var agentType string

		err := rows.Scan(
			&tc.ToolCallID,
			&tc.ToolID,
			&tc.MessageID,
			&tc.UserMessageID,
			&tc.SessionID,
			&tc.UserID,
			&agentType,
			&tc.FunctionName,
			&tc.DisplayLabel,
			&tc.Arguments,
			&tc.Response,
			&tc.ResponseLength,
			&tc.DurationMs,
			&tc.Status,
			&tc.Error,
			&createdAt,
			&updatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan tool call: %w", err)
		}

		tc.AgentType = model.AgentType(agentType)
		tc.CreatedAt = time.Unix(createdAt, 0)
		tc.UpdatedAt = time.Unix(updatedAt, 0)
		toolCalls = append(toolCalls, tc)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating tool calls: %w", err)
	}

	return toolCalls, nil
}

// GetAllToolCalls returns all tool calls
func (s *SQLiteStore) GetAllToolCalls() ([]*model.ToolCall, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT tool_call_id, tool_id, message_id, COALESCE(user_message_id,'') as user_message_id, session_id, user_id, agent_type, function_name, COALESCE(display_label,'') as display_label, arguments, response, response_length, duration_ms, status, error, created_at, updated_at
		FROM tool_calls ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query tool calls: %w", err)
	}
	defer rows.Close()

	var toolCalls []*model.ToolCall
	for rows.Next() {
		tc := &model.ToolCall{}
		var createdAt, updatedAt int64
		var agentType string

		err := rows.Scan(
			&tc.ToolCallID,
			&tc.ToolID,
			&tc.MessageID,
			&tc.UserMessageID,
			&tc.SessionID,
			&tc.UserID,
			&agentType,
			&tc.FunctionName,
			&tc.DisplayLabel,
			&tc.Arguments,
			&tc.Response,
			&tc.ResponseLength,
			&tc.DurationMs,
			&tc.Status,
			&tc.Error,
			&createdAt,
			&updatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan tool call: %w", err)
		}

		tc.AgentType = model.AgentType(agentType)
		tc.CreatedAt = time.Unix(createdAt, 0)
		tc.UpdatedAt = time.Unix(updatedAt, 0)
		toolCalls = append(toolCalls, tc)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating tool calls: %w", err)
	}

	return toolCalls, nil
}

// GetToolCallByID returns a tool call by its ID
func (s *SQLiteStore) GetToolCallByID(toolCallID string) (*model.ToolCall, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	row := s.db.QueryRow(
		`SELECT tool_call_id, tool_id, message_id, COALESCE(user_message_id,'') as user_message_id, session_id, user_id, agent_type, function_name, COALESCE(display_label,'') as display_label, arguments, response, response_length, duration_ms, status, error, created_at, updated_at
		FROM tool_calls WHERE tool_call_id = ?`,
		toolCallID,
	)

	tc := &model.ToolCall{}
	var createdAt, updatedAt int64
	var agentType string

	err := row.Scan(
		&tc.ToolCallID,
		&tc.ToolID,
		&tc.MessageID,
		&tc.UserMessageID,
		&tc.SessionID,
		&tc.UserID,
		&agentType,
		&tc.FunctionName,
		&tc.DisplayLabel,
		&tc.Arguments,
		&tc.Response,
		&tc.ResponseLength,
		&tc.DurationMs,
		&tc.Status,
		&tc.Error,
		&createdAt,
		&updatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil // optional lookup: not found is not an error (contract parity)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get tool call: %w", err)
	}

	tc.AgentType = model.AgentType(agentType)
	tc.CreatedAt = time.Unix(createdAt, 0)
	tc.UpdatedAt = time.Unix(updatedAt, 0)

	return tc, nil
}

// GetToolCallByToolID returns a tool call by its ToolID (sequential ID)
func (s *SQLiteStore) GetToolCallByToolID(toolID string) (*model.ToolCall, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.errIfAmbiguousLocked("tool_calls", "tool_id", toolID); err != nil {
		return nil, err
	}

	row := s.db.QueryRow(
		`SELECT tool_call_id, tool_id, message_id, COALESCE(user_message_id,'') as user_message_id, session_id, user_id, agent_type, function_name, COALESCE(display_label,'') as display_label, arguments, response, response_length, duration_ms, status, error, created_at, updated_at
		FROM tool_calls WHERE tool_id = ?`,
		toolID,
	)

	tc := &model.ToolCall{}
	var createdAt, updatedAt int64
	var agentType string

	err := row.Scan(
		&tc.ToolCallID,
		&tc.ToolID,
		&tc.MessageID,
		&tc.UserMessageID,
		&tc.SessionID,
		&tc.UserID,
		&agentType,
		&tc.FunctionName,
		&tc.DisplayLabel,
		&tc.Arguments,
		&tc.Response,
		&tc.ResponseLength,
		&tc.DurationMs,
		&tc.Status,
		&tc.Error,
		&createdAt,
		&updatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil // optional lookup: not found is not an error (contract parity)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get tool call by tool ID: %w", err)
	}

	tc.AgentType = model.AgentType(agentType)
	tc.CreatedAt = time.Unix(createdAt, 0)
	tc.UpdatedAt = time.Unix(updatedAt, 0)

	return tc, nil
}

// PutSummarizationLog stores a summarization log entry in the database
func (s *SQLiteStore) PutSummarizationLog(log *model.SummarizationLog) error {
	fillLogIDs(log)
	if log == nil {
		return fmt.Errorf("summarization log cannot be nil")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	createdAt := log.CreatedAt.Unix()
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
		log.CreatedAt = time.Now()
	}

	var completedAt *int64
	if !log.CompletedAt.IsZero() {
		ts := log.CompletedAt.Unix()
		completedAt = &ts
	}

	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO summarization_logs (
			log_id, session_id, user_id, session_title, previous_summary, previous_tags,
			messages_before_count, messages_after_count, archived_messages_count,
			prompt_sent, response_received, model_used, requested_model,
			generated_summary, generated_tags, generated_title,
			prompt_tokens, completion_tokens, total_tokens, duration_ms,
			status, error_message, summarization_type, created_at, completed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		log.LogID,
		log.SessionID,
		log.UserID,
		log.SessionTitle,
		log.PreviousSummary,
		log.PreviousTags,
		log.MessagesBeforeCount,
		log.MessagesAfterCount,
		log.ArchivedMessagesCount,
		log.PromptSent,
		log.ResponseReceived,
		log.ModelUsed,
		log.RequestedModel,
		log.GeneratedSummary,
		log.GeneratedTags,
		log.GeneratedTitle,
		log.PromptTokens,
		log.CompletionTokens,
		log.TotalTokens,
		log.DurationMs,
		log.Status,
		log.ErrorMessage,
		log.SummarizationType,
		createdAt,
		completedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to store summarization log: %w", err)
	}

	return nil
}

const summarizationLogSelect = `SELECT log_id, session_id, user_id, session_title, previous_summary, previous_tags,
			messages_before_count, messages_after_count, archived_messages_count,
			prompt_sent, response_received, model_used, requested_model,
			generated_summary, generated_tags, generated_title,
			prompt_tokens, completion_tokens, total_tokens, duration_ms,
			status, error_message, summarization_type, created_at, completed_at`

// GetSummarizationLogsBySession returns all summarization logs for a session.
// Numeric session ids require GetUserSummarizationLogsBySession.
func (s *SQLiteStore) GetSummarizationLogsBySession(sessionID string) ([]*model.SummarizationLog, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.errIfAmbiguousLocked("summarization_logs", "session_id", sessionID); err != nil {
		return nil, err
	}

	rows, err := s.db.Query(
		`SELECT log_id, session_id, user_id, session_title, previous_summary, previous_tags,
			messages_before_count, messages_after_count, archived_messages_count,
			prompt_sent, response_received, model_used, requested_model,
			generated_summary, generated_tags, generated_title,
			prompt_tokens, completion_tokens, total_tokens, duration_ms,
			status, error_message, summarization_type, created_at, completed_at
		FROM summarization_logs WHERE session_id = ? ORDER BY created_at DESC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query summarization logs: %w", err)
	}
	defer rows.Close()

	return s.scanSummarizationLogs(rows)
}

// GetUserSummarizationLogsBySession returns one owner's summarization logs.
func (s *SQLiteStore) GetUserSummarizationLogsBySession(userID, sessionID string) ([]*model.SummarizationLog, error) {
	if err := requireOwnerID("summarization log", userID, sessionID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(
		summarizationLogSelect+`
		FROM summarization_logs WHERE user_id = ? AND session_id = ? ORDER BY created_at DESC`,
		userID, sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query summarization logs: %w", err)
	}
	defer rows.Close()
	return s.scanSummarizationLogs(rows)
}

// GetAllSummarizationLogs returns all summarization logs
func (s *SQLiteStore) GetAllSummarizationLogs() ([]*model.SummarizationLog, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT log_id, session_id, user_id, session_title, previous_summary, previous_tags,
			messages_before_count, messages_after_count, archived_messages_count,
			prompt_sent, response_received, model_used, requested_model,
			generated_summary, generated_tags, generated_title,
			prompt_tokens, completion_tokens, total_tokens, duration_ms,
			status, error_message, summarization_type, created_at, completed_at
		FROM summarization_logs ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query summarization logs: %w", err)
	}
	defer rows.Close()

	return s.scanSummarizationLogs(rows)
}

// scanSummarizationLogs scans rows into SummarizationLog objects
func (s *SQLiteStore) scanSummarizationLogs(rows *sql.Rows) ([]*model.SummarizationLog, error) {
	var logs []*model.SummarizationLog
	for rows.Next() {
		log := &model.SummarizationLog{}
		var createdAt int64
		var completedAt sql.NullInt64
		var sessionTitle, previousSummary, previousTags sql.NullString
		var requestedModel, generatedSummary, generatedTags, generatedTitle sql.NullString
		var summarizationType sql.NullString

		err := rows.Scan(
			&log.LogID,
			&log.SessionID,
			&log.UserID,
			&sessionTitle,
			&previousSummary,
			&previousTags,
			&log.MessagesBeforeCount,
			&log.MessagesAfterCount,
			&log.ArchivedMessagesCount,
			&log.PromptSent,
			&log.ResponseReceived,
			&log.ModelUsed,
			&requestedModel,
			&generatedSummary,
			&generatedTags,
			&generatedTitle,
			&log.PromptTokens,
			&log.CompletionTokens,
			&log.TotalTokens,
			&log.DurationMs,
			&log.Status,
			&log.ErrorMessage,
			&summarizationType,
			&createdAt,
			&completedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan summarization log: %w", err)
		}

		log.CreatedAt = time.Unix(createdAt, 0)
		if completedAt.Valid {
			log.CompletedAt = time.Unix(completedAt.Int64, 0)
		}
		if sessionTitle.Valid {
			log.SessionTitle = sessionTitle.String
		}
		if previousSummary.Valid {
			log.PreviousSummary = previousSummary.String
		}
		if previousTags.Valid {
			log.PreviousTags = previousTags.String
		}
		if requestedModel.Valid {
			log.RequestedModel = requestedModel.String
		}
		if generatedSummary.Valid {
			log.GeneratedSummary = generatedSummary.String
		}
		if generatedTags.Valid {
			log.GeneratedTags = generatedTags.String
		}
		if generatedTitle.Valid {
			log.GeneratedTitle = generatedTitle.String
		}
		if summarizationType.Valid {
			log.SummarizationType = summarizationType.String
		}

		logs = append(logs, log)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating summarization logs: %w", err)
	}

	return logs, nil
}

// ============================================================================
// Route traces (Core decision/forward DAGs)
// ============================================================================

// PutRouteTrace upserts a route trace keyed by TraceID. The full DAG is stored
// as JSON in the data column.
func (s *SQLiteStore) PutRouteTrace(trace *model.RouteTrace) error {
	fillRouteTraceIDs(trace)
	if trace == nil {
		return fmt.Errorf("route trace cannot be nil")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	createdAt := trace.CreatedAt.Unix()
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
		trace.CreatedAt = time.Unix(createdAt, 0)
	}

	data, err := json.Marshal(trace)
	if err != nil {
		return fmt.Errorf("failed to marshal route trace: %w", err)
	}

	_, err = s.db.Exec(
		`INSERT OR REPLACE INTO route_traces (trace_id, session_id, user_id, status, data, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		trace.TraceID, trace.SessionID, trace.UserID, trace.Status, string(data), createdAt,
	)
	if err != nil {
		return fmt.Errorf("failed to store route trace: %w", err)
	}
	return nil
}

// GetRouteTraceByID returns the trace by id, or (nil, nil) when not found.
func (s *SQLiteStore) GetRouteTraceByID(traceID string) (*model.RouteTrace, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.errIfAmbiguousLocked("route_traces", "trace_id", traceID); err != nil {
		return nil, err
	}

	var data []byte
	err := s.db.QueryRow(`SELECT data FROM route_traces WHERE trace_id = ?`, traceID).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query route trace: %w", err)
	}
	trace := &model.RouteTrace{}
	if err := json.Unmarshal(data, trace); err != nil {
		return nil, fmt.Errorf("failed to unmarshal route trace: %w", err)
	}
	return trace, nil
}

// GetRouteTracesBySession returns all traces for a session, newest first.
func (s *SQLiteStore) GetRouteTracesBySession(sessionID string) ([]*model.RouteTrace, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT data FROM route_traces WHERE session_id = ? ORDER BY created_at DESC, trace_id DESC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query route traces: %w", err)
	}
	defer rows.Close()
	return scanRouteTraces(rows)
}

// GetUserRouteTracesBySession returns traces for one user-owned session.
func (s *SQLiteStore) GetUserRouteTracesBySession(userID, sessionID string) ([]*model.RouteTrace, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT data FROM route_traces WHERE user_id = ? AND session_id = ? ORDER BY created_at DESC, trace_id DESC`,
		userID, sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query route traces: %w", err)
	}
	defer rows.Close()
	return scanRouteTraces(rows)
}

// GetRouteTracesByUser returns all traces for a user, newest first.
func (s *SQLiteStore) GetRouteTracesByUser(userID string) ([]*model.RouteTrace, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT data FROM route_traces WHERE user_id = ? ORDER BY created_at DESC, trace_id DESC`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query route traces: %w", err)
	}
	defer rows.Close()
	return scanRouteTraces(rows)
}

// GetAllRouteTraces returns all traces across all sessions, newest first.
func (s *SQLiteStore) GetAllRouteTraces() ([]*model.RouteTrace, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`SELECT data FROM route_traces ORDER BY created_at DESC, trace_id DESC`)
	if err != nil {
		return nil, fmt.Errorf("failed to query route traces: %w", err)
	}
	defer rows.Close()
	return scanRouteTraces(rows)
}

// scanRouteTraces decodes the JSON data column of each row into a RouteTrace.
func scanRouteTraces(rows *sql.Rows) ([]*model.RouteTrace, error) {
	var traces []*model.RouteTrace
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, fmt.Errorf("failed to scan route trace: %w", err)
		}
		trace := &model.RouteTrace{}
		if err := json.Unmarshal(data, trace); err != nil {
			return nil, fmt.Errorf("failed to unmarshal route trace: %w", err)
		}
		traces = append(traces, trace)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating route traces: %w", err)
	}
	return traces, nil
}

// ==================== Reviews (human-in-the-loop) ====================

// PutReviewRequest upserts a review request keyed by ID. The full request is
// stored as JSON in the data column; request_id/user_id/status/decided_at are
// projected into columns for indexing and pending-list queries.
func (s *SQLiteStore) PutReviewRequest(r *model.ReviewRequest) error {
	if r == nil {
		return fmt.Errorf("review request cannot be nil")
	}
	if r.ID == "" {
		return fmt.Errorf("review request must have an ID")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	createdAt := r.CreatedAt.Unix()
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
		r.CreatedAt = time.Unix(createdAt, 0)
	}
	var decidedAt int64
	if !r.DecidedAt.IsZero() {
		decidedAt = r.DecidedAt.Unix()
	}

	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("failed to marshal review request: %w", err)
	}

	_, err = s.execWrite(
		`INSERT OR REPLACE INTO reviews (request_id, session_id, user_id, status, data, created_at, decided_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.SessionID, r.UserID, string(r.Status), string(data), createdAt, decidedAt,
	)
	if err != nil {
		return fmt.Errorf("failed to store review request: %w", err)
	}
	return nil
}

// GetReviewRequest returns the review request by id, or (nil, nil) when absent.
func (s *SQLiteStore) GetReviewRequest(id string) (*model.ReviewRequest, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var data string
	err := s.db.QueryRow(`SELECT data FROM reviews WHERE request_id = ?`, id).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query review request: %w", err)
	}
	r := &model.ReviewRequest{}
	if err := json.Unmarshal([]byte(data), r); err != nil {
		return nil, fmt.Errorf("failed to unmarshal review request: %w", err)
	}
	return r, nil
}

// ListPendingReviews returns pending review requests newest first. userID == ""
// returns pending requests across all users.
func (s *SQLiteStore) ListPendingReviews(userID string) ([]*model.ReviewRequest, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var rows *sql.Rows
	var err error
	if userID == "" {
		rows, err = s.db.Query(
			`SELECT data FROM reviews WHERE status = ? ORDER BY created_at DESC, request_id DESC`,
			string(model.ReviewPending),
		)
	} else {
		rows, err = s.db.Query(
			`SELECT data FROM reviews WHERE user_id = ? AND status = ? ORDER BY created_at DESC, request_id DESC`,
			userID, string(model.ReviewPending),
		)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query pending reviews: %w", err)
	}
	defer rows.Close()
	return scanReviewRequests(rows)
}

func scanReviewRequests(rows *sql.Rows) ([]*model.ReviewRequest, error) {
	var reqs []*model.ReviewRequest
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, fmt.Errorf("failed to scan review request: %w", err)
		}
		r := &model.ReviewRequest{}
		if err := json.Unmarshal([]byte(data), r); err != nil {
			return nil, fmt.Errorf("failed to unmarshal review request: %w", err)
		}
		reqs = append(reqs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating review requests: %w", err)
	}
	return reqs, nil
}

// PutTaskSchedule upserts a persistent scheduled task.
func (s *SQLiteStore) PutTaskSchedule(schedule *model.TaskSchedule) error {
	fillScheduleIDs(schedule)
	if err := schedule.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(schedule)
	if err != nil {
		return fmt.Errorf("failed to marshal task schedule: %w", err)
	}
	_, err = s.execWrite(
		`INSERT INTO task_schedules
			(schedule_id, user_id, session_id, status, next_run_at, data, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(user_id, schedule_id) DO UPDATE SET
			user_id=excluded.user_id,
			session_id=excluded.session_id,
			status=excluded.status,
			next_run_at=excluded.next_run_at,
			data=excluded.data,
			updated_at=excluded.updated_at`,
		schedule.ScheduleID, schedule.UserID, schedule.SessionID, string(schedule.Status),
		schedule.NextRunAt.Unix(), string(data), schedule.CreatedAt.Unix(), schedule.UpdatedAt.Unix(),
	)
	if err != nil {
		return fmt.Errorf("failed to store task schedule: %w", err)
	}
	return nil
}

// GetTaskSchedule returns a schedule by id, or (nil, nil) when absent.
func (s *SQLiteStore) GetTaskSchedule(scheduleID string) (*model.TaskSchedule, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if err := s.errIfAmbiguousLocked("task_schedules", "schedule_id", scheduleID); err != nil {
		return nil, err
	}

	var data string
	err := s.db.QueryRow(`SELECT data FROM task_schedules WHERE schedule_id = ?`, scheduleID).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query task schedule: %w", err)
	}
	schedule := &model.TaskSchedule{}
	if err := json.Unmarshal([]byte(data), schedule); err != nil {
		return nil, fmt.Errorf("failed to unmarshal task schedule: %w", err)
	}
	return schedule, nil
}

// ListTaskSchedules returns schedules newest first. Empty userID lists all.
func (s *SQLiteStore) ListTaskSchedules(userID string) ([]*model.TaskSchedule, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var rows *sql.Rows
	var err error
	if userID == "" {
		rows, err = s.db.Query(`SELECT data FROM task_schedules ORDER BY created_at DESC, schedule_id DESC`)
	} else {
		rows, err = s.db.Query(
			`SELECT data FROM task_schedules WHERE user_id = ? ORDER BY created_at DESC, schedule_id DESC`,
			userID,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list task schedules: %w", err)
	}
	defer rows.Close()

	var schedules []*model.TaskSchedule
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, fmt.Errorf("failed to scan task schedule: %w", err)
		}
		schedule := &model.TaskSchedule{}
		if err := json.Unmarshal([]byte(data), schedule); err != nil {
			return nil, fmt.Errorf("failed to unmarshal task schedule: %w", err)
		}
		schedules = append(schedules, schedule)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating task schedules: %w", err)
	}
	return schedules, nil
}

// DeleteTaskSchedule removes the owner's schedule and its run history atomically.
func (s *SQLiteStore) DeleteTaskSchedule(userID, scheduleID string) error {
	if err := requireOwnerID("task schedule", userID, scheduleID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin delete task schedule: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM task_schedule_runs WHERE user_id = ? AND schedule_id = ?`, userID, scheduleID); err != nil {
		tx.Rollback()
		return fmt.Errorf("delete task schedule runs: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM task_schedules WHERE user_id = ? AND schedule_id = ?`, userID, scheduleID); err != nil {
		tx.Rollback()
		return fmt.Errorf("delete task schedule: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete task schedule: %w", err)
	}
	auditDeletion("task_schedule", scheduleID, userID)
	return nil
}

// PutTaskScheduleRun upserts one run-history record.
func (s *SQLiteStore) PutTaskScheduleRun(run *model.TaskScheduleRun) error {
	if run == nil || strings.TrimSpace(run.RunID) == "" || strings.TrimSpace(run.ScheduleID) == "" {
		return fmt.Errorf("run_id and schedule_id are required")
	}
	if strings.TrimSpace(run.UserID) == "" {
		return fmt.Errorf("run user_id is required")
	}
	data, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("failed to marshal task schedule run: %w", err)
	}
	_, err = s.execWrite(upsertTaskScheduleRunSQL(), taskScheduleRunArgs(run, string(data))...)
	if err != nil {
		return fmt.Errorf("failed to store task schedule run: %w", err)
	}
	return nil
}

// ListTaskScheduleRuns returns newest runs first for one owner.
func (s *SQLiteStore) ListTaskScheduleRuns(userID, scheduleID string, limit int) ([]*model.TaskScheduleRun, error) {
	if err := requireOwnerID("task schedule run", userID, scheduleID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(
		`SELECT data FROM task_schedule_runs WHERE user_id = ? AND schedule_id = ? ORDER BY started_at DESC, run_id DESC LIMIT ?`,
		userID, scheduleID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list task schedule runs: %w", err)
	}
	defer rows.Close()

	var runs []*model.TaskScheduleRun
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, fmt.Errorf("failed to scan task schedule run: %w", err)
		}
		run := &model.TaskScheduleRun{}
		if err := json.Unmarshal([]byte(data), run); err != nil {
			return nil, fmt.Errorf("failed to unmarshal task schedule run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating task schedule runs: %w", err)
	}
	return runs, nil
}

// FinishTaskScheduleRun persists the completed run and parent schedule together.
func (s *SQLiteStore) FinishTaskScheduleRun(schedule *model.TaskSchedule, run *model.TaskScheduleRun) error {
	if schedule == nil {
		return fmt.Errorf("schedule is required")
	}
	if err := schedule.Validate(); err != nil {
		return err
	}
	if run == nil || strings.TrimSpace(run.RunID) == "" || strings.TrimSpace(run.ScheduleID) == "" {
		return fmt.Errorf("run_id and schedule_id are required")
	}
	if strings.TrimSpace(run.UserID) == "" || run.UserID != schedule.UserID {
		return fmt.Errorf("run user_id must match schedule owner")
	}
	if run.ScheduleID != schedule.ScheduleID {
		return fmt.Errorf("run schedule_id must match parent")
	}
	runData, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("failed to marshal task schedule run: %w", err)
	}
	scheduleData, err := json.Marshal(schedule)
	if err != nil {
		return fmt.Errorf("failed to marshal task schedule: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin finish task schedule run: %w", err)
	}
	if _, err := tx.Exec(upsertTaskScheduleRunSQL(), taskScheduleRunArgs(run, string(runData))...); err != nil {
		tx.Rollback()
		return fmt.Errorf("finish task schedule run: %w", err)
	}
	if _, err := tx.Exec(
		upsertTaskScheduleSQL(),
		schedule.ScheduleID, schedule.UserID, schedule.SessionID, string(schedule.Status),
		schedule.NextRunAt.Unix(), string(scheduleData), schedule.CreatedAt.Unix(), schedule.UpdatedAt.Unix(),
	); err != nil {
		tx.Rollback()
		return fmt.Errorf("finish task schedule: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit finish task schedule run: %w", err)
	}
	return nil
}

// PutWorkflowRun upserts a durable Core workflow and its task DAG.
func (s *SQLiteStore) PutWorkflowRun(workflow *model.WorkflowRun) error {
	fillWorkflowIDs(workflow)
	if _, err := workflow.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(workflow)
	if err != nil {
		return fmt.Errorf("failed to marshal workflow run: %w", err)
	}
	_, err = s.execWrite(
		`INSERT INTO workflow_runs
			(workflow_id, user_id, session_id, status, data, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(user_id, workflow_id) DO UPDATE SET
			user_id=excluded.user_id,
			session_id=excluded.session_id,
			status=excluded.status,
			data=excluded.data,
			updated_at=excluded.updated_at`,
		workflow.WorkflowID, workflow.UserID, workflow.SessionID, string(workflow.Status),
		string(data), workflow.CreatedAt.Unix(), workflow.UpdatedAt.Unix(),
	)
	if err != nil {
		return fmt.Errorf("failed to store workflow run: %w", err)
	}
	return nil
}

// GetWorkflowRun returns a workflow by id, or (nil, nil) when absent.
func (s *SQLiteStore) GetWorkflowRun(workflowID string) (*model.WorkflowRun, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if err := s.errIfAmbiguousLocked("workflow_runs", "workflow_id", workflowID); err != nil {
		return nil, err
	}

	var data string
	err := s.db.QueryRow(`SELECT data FROM workflow_runs WHERE workflow_id = ?`, workflowID).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query workflow run: %w", err)
	}
	workflow := &model.WorkflowRun{}
	if err := json.Unmarshal([]byte(data), workflow); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow run: %w", err)
	}
	return workflow, nil
}

// ListWorkflowRuns returns workflows newest-first. Empty userID lists all.
func (s *SQLiteStore) ListWorkflowRuns(userID string, limit int) ([]*model.WorkflowRun, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	var rows *sql.Rows
	var err error
	if userID == "" {
		rows, err = s.db.Query(
			`SELECT data FROM workflow_runs ORDER BY created_at DESC, workflow_id DESC LIMIT ?`,
			limit,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT data FROM workflow_runs WHERE user_id = ? ORDER BY created_at DESC, workflow_id DESC LIMIT ?`,
			userID, limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list workflow runs: %w", err)
	}
	defer rows.Close()

	var workflows []*model.WorkflowRun
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, fmt.Errorf("failed to scan workflow run: %w", err)
		}
		workflow := &model.WorkflowRun{}
		if err := json.Unmarshal([]byte(data), workflow); err != nil {
			return nil, fmt.Errorf("failed to unmarshal workflow run: %w", err)
		}
		workflows = append(workflows, workflow)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating workflow runs: %w", err)
	}
	return workflows, nil
}

func scanOpenedFiles(rows *sql.Rows) ([]*model.OpenedFile, error) {
	var files []*model.OpenedFile
	for rows.Next() {
		f := &model.OpenedFile{}
		var openedAt, closedAt int64
		var isOpenInt int
		if err := rows.Scan(
			&f.FileID, &f.SessionID, &f.UserID, &f.FilePath, &f.FileName,
			&openedAt, &closedAt, &isOpenInt,
		); err != nil {
			return nil, fmt.Errorf("failed to scan opened file: %w", err)
		}
		f.OpenedAt = time.Unix(openedAt, 0)
		if closedAt > 0 {
			f.ClosedAt = time.Unix(closedAt, 0)
		}
		f.IsOpen = isOpenInt != 0
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating opened files: %w", err)
	}
	return files, nil
}

// Ensure SQLiteStore implements model.SessionStore and debuger.DebugStore
var (
	_ model.SessionStore = (*SQLiteStore)(nil)
	_ debuger.DebugStore = (*SQLiteStore)(nil)
)
