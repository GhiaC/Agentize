package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS knowledge_events (
  tree_id TEXT NOT NULL,
  sequence INTEGER NOT NULL,
  event_id TEXT NOT NULL,
  event_type TEXT NOT NULL,
  schema_version INTEGER NOT NULL,
  payload BLOB NOT NULL,
  payload_sha256 TEXT NOT NULL,
  idempotency_key TEXT NOT NULL DEFAULT '',
  actor_user_id TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  PRIMARY KEY (tree_id, sequence),
  UNIQUE (tree_id, event_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS knowledge_events_idempotency
  ON knowledge_events(tree_id, idempotency_key)
  WHERE idempotency_key <> '';
`

type SQLiteEventStore struct {
	db *sql.DB
	mu sync.Mutex
}

func OpenSQLiteEventStore(filename string) (*SQLiteEventStore, error) {
	if filename == "" {
		return nil, fmt.Errorf("knowledge event store path is required")
	}
	if filename != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
			return nil, fmt.Errorf("create knowledge event store directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", filename)
	if err != nil {
		return nil, err
	}
	store := &SQLiteEventStore{db: db}
	if _, err := db.Exec(sqliteSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create knowledge event schema: %w", err)
	}
	return store, nil
}

func (s *SQLiteEventStore) Close() error { return s.db.Close() }

func (s *SQLiteEventStore) Append(ctx context.Context, event Event, expected int64) (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, err
	}
	defer tx.Rollback()
	var current int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(sequence), 0) FROM knowledge_events WHERE tree_id = ?", event.TreeID).Scan(&current); err != nil {
		return Event{}, err
	}
	if current != expected {
		return Event{}, fmt.Errorf("knowledge sequence conflict: expected %d, got %d", expected, current)
	}
	if event.IdempotencyKey != "" {
		var existing Event
		err := tx.QueryRowContext(ctx, `SELECT event_id, tree_id, sequence, event_type, schema_version, payload, payload_sha256, idempotency_key, actor_user_id, created_at FROM knowledge_events WHERE tree_id = ? AND idempotency_key = ?`, event.TreeID, event.IdempotencyKey).Scan(&existing.ID, &existing.TreeID, &existing.Sequence, &existing.Type, &existing.SchemaVersion, &existing.Payload, &existing.PayloadSHA256, &existing.IdempotencyKey, &existing.ActorUserID, &existing.CreatedAt)
		if err == nil {
			return existing, nil
		}
		if err != sql.ErrNoRows {
			return Event{}, err
		}
	}
	event.Sequence = current + 1
	if event.CreatedAt.IsZero() {
		event.CreatedAt = nowUTC()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_events(tree_id, sequence, event_id, event_type, schema_version, payload, payload_sha256, idempotency_key, actor_user_id, created_at) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, event.TreeID, event.Sequence, event.ID, event.Type, event.SchemaVersion, []byte(event.Payload), event.PayloadSHA256, event.IdempotencyKey, event.ActorUserID, event.CreatedAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00")); err != nil {
		return Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return Event{}, err
	}
	return event, nil
}

func (s *SQLiteEventStore) List(ctx context.Context, treeID string) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT event_id, tree_id, sequence, event_type, schema_version, payload, payload_sha256, idempotency_key, actor_user_id, created_at FROM knowledge_events WHERE tree_id = ? ORDER BY sequence`, treeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Event
	for rows.Next() {
		var event Event
		var created string
		if err := rows.Scan(&event.ID, &event.TreeID, &event.Sequence, &event.Type, &event.SchemaVersion, &event.Payload, &event.PayloadSHA256, &event.IdempotencyKey, &event.ActorUserID, &created); err != nil {
			return nil, err
		}
		event.CreatedAt, err = parseTime(created)
		if err != nil {
			return nil, err
		}
		result = append(result, event)
	}
	return result, rows.Err()
}

func (s *SQLiteEventStore) FindByIdempotency(treeID, key string) (Event, bool) {
	var event Event
	var created string
	err := s.db.QueryRow(`SELECT event_id, tree_id, sequence, event_type, schema_version, payload, payload_sha256, idempotency_key, actor_user_id, created_at FROM knowledge_events WHERE tree_id = ? AND idempotency_key = ?`, treeID, key).Scan(&event.ID, &event.TreeID, &event.Sequence, &event.Type, &event.SchemaVersion, &event.Payload, &event.PayloadSHA256, &event.IdempotencyKey, &event.ActorUserID, &created)
	if err != nil {
		return Event{}, false
	}
	event.CreatedAt, err = parseTime(created)
	return event, err == nil
}

func (s *SQLiteEventStore) ExportJSON(ctx context.Context, treeID string) ([]byte, error) {
	events, err := s.List(ctx, treeID)
	if err != nil {
		return nil, err
	}
	return json.Marshal(events)
}

func nowUTC() time.Time                         { return time.Now().UTC() }
func parseTime(value string) (time.Time, error) { return time.Parse(time.RFC3339Nano, value) }
