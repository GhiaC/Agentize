package mcpauth

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// NewSQLiteStore shares the host's SQLite handle; its lifecycle remains host-owned.
func NewSQLiteStore(db *sql.DB) (*SQLStore, error) {
	if db == nil {
		return nil, fmt.Errorf("MCP SQLite handle is required")
	}
	r := &SQLStore{db: &ledgerDB{DB: db, sqlite: true}}
	schema := strings.Replace(PostgreSQLSchema, "ALTER TABLE mcp_usage ADD COLUMN IF NOT EXISTS detail TEXT NOT NULL DEFAULT '';", "", 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := r.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS mcp_ledger_lock (id INTEGER PRIMARY KEY CHECK(id=1)); INSERT OR IGNORE INTO mcp_ledger_lock(id) VALUES(1);`+schema); err != nil {
		return nil, fmt.Errorf("initialize MCP SQLite schema: %w", err)
	}
	return r, nil
}

const sqliteNow = `(strftime('%Y-%m-%dT%H:%M:%f','now') || '000000Z')`

var ledgerPlaceholder = regexp.MustCompile(`\$([0-9]+)`)

type ledgerDB struct {
	*sql.DB
	sqlite bool
}
type ledgerTx struct {
	*sql.Tx
	sqlite bool
}

func ledgerSQL(sqlite bool, query string, args []any) (string, []any) {
	if !sqlite {
		return query, args
	}
	if strings.Contains(query, "pg_advisory_xact_lock") {
		return "SELECT 1", nil
	}
	query = ledgerPlaceholder.ReplaceAllString(query, "?${1}")
	query = strings.ReplaceAll(query, " FOR UPDATE", "")
	query = strings.ReplaceAll(query, "TEXT[]", "TEXT")
	query = strings.ReplaceAll(query, "TIMESTAMPTZ", "TIMESTAMP")
	query = strings.ReplaceAll(query, "BIGSERIAL PRIMARY KEY", "INTEGER PRIMARY KEY AUTOINCREMENT")
	query = strings.ReplaceAll(query, "now()", sqliteNow)
	out := append([]any(nil), args...)
	for i, v := range out {
		if t, ok := v.(time.Time); ok {
			out[i] = t.UTC().Format("2006-01-02T15:04:05.000000000Z")
		}
	}
	return query, out
}
func (d *ledgerDB) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	q, args = ledgerSQL(d.sqlite, q, args)
	if d.sqlite {
		conn, err := d.DB.Conn(ctx)
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		if _, err = conn.ExecContext(ctx, `PRAGMA busy_timeout=10000`); err != nil {
			return nil, err
		}
		return conn.ExecContext(ctx, q, args...)
	}
	return d.DB.ExecContext(ctx, q, args...)
}
func (d *ledgerDB) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	q, args = ledgerSQL(d.sqlite, q, args)
	return d.DB.QueryContext(ctx, q, args...)
}
func (d *ledgerDB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	q, args = ledgerSQL(d.sqlite, q, args)
	return d.DB.QueryRowContext(ctx, q, args...)
}
func (d *ledgerDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*ledgerTx, error) {
	tx, err := d.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	if d.sqlite {
		if _, err = tx.ExecContext(ctx, `PRAGMA busy_timeout=10000`); err != nil {
			tx.Rollback()
			return nil, err
		}
		// Reserve the writer before any read, across handles/processes sharing this file.
		if _, err = tx.ExecContext(ctx, `UPDATE mcp_ledger_lock SET id=id WHERE id=1`); err != nil {
			tx.Rollback()
			return nil, err
		}
	}
	return &ledgerTx{Tx: tx, sqlite: d.sqlite}, nil
}
func (t *ledgerTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	q, args = ledgerSQL(t.sqlite, q, args)
	return t.Tx.ExecContext(ctx, q, args...)
}
func (t *ledgerTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	q, args = ledgerSQL(t.sqlite, q, args)
	return t.Tx.QueryRowContext(ctx, q, args...)
}
