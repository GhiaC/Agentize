package mcpauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"errors"
	"time"

	"github.com/lib/pq"
	"github.com/oklog/ulid/v2"
)

// Approval binds a bot decision and single-use credential delivery to one identity.
type Approval struct {
	ID           string        `json:"id"`
	Owner        string        `json:"-"`
	Identity     string        `json:"identity"`
	Name         string        `json:"name"`
	Status       string        `json:"status"`
	TTL          time.Duration `json:"token_ttl"`
	Scopes       []string      `json:"scopes"`
	ExpiresAt    time.Time     `json:"expires_at"`
	ChatID       int64         `json:"-"`
	MessageID    int           `json:"-"`
	CredentialID string        `json:"credential_id,omitempty"`
}

// InitApprovals installs the host approval surface alongside the credential ledger.
func (r *PostgresStore) InitApprovals(ctx context.Context) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || ':mcp-approvals-schema',0))`); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS mcp_approvals (
 id TEXT PRIMARY KEY, owner TEXT NOT NULL, identity TEXT NOT NULL, name TEXT NOT NULL,
 secret_hash TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('pending','approved','rejected','consumed','cancelled')),
 ttl_ns BIGINT NOT NULL CHECK(ttl_ns>0), scopes TEXT[] NOT NULL,
 created_at TIMESTAMPTZ NOT NULL, expires_at TIMESTAMPTZ NOT NULL,
 chat_id BIGINT NOT NULL DEFAULT 0, message_id BIGINT NOT NULL DEFAULT 0,
 credential_id TEXT NOT NULL DEFAULT '', decided_at TIMESTAMPTZ);
 CREATE INDEX IF NOT EXISTS mcp_approvals_owner_expiry ON mcp_approvals(owner,expires_at)`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) RequestApproval(ctx context.Context, owner, identity, name string, ttl, deadline time.Duration) (Approval, string, error) {
	r, ok := s.store.(*PostgresStore)
	if !ok || ttl <= 0 || ttl > maxTTLDays*24*time.Hour || deadline <= 0 || deadline > 15*time.Minute || identity == "" {
		return Approval{}, "", ErrInvalid
	}
	if err := s.userAllowed(ctx, owner); err != nil {
		return Approval{}, "", err
	}
	name, err := cleanName(name)
	if err != nil {
		return Approval{}, "", err
	}
	secret, err := randomToken()
	if err != nil {
		return Approval{}, "", ErrUnavailable
	}
	now := s.now().UTC()
	a := Approval{ID: ulid.MustNew(ulid.Timestamp(now), rand.Reader).String(), Owner: owner, Identity: identity, Name: name, Status: "pending", TTL: ttl, Scopes: append([]string(nil), s.scopes...), ExpiresAt: now.Add(deadline)}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Approval{}, "", ErrUnavailable
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "mcp-approval:"+owner); err != nil {
		return Approval{}, "", ErrUnavailable
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM mcp_approvals WHERE owner=$1 AND expires_at>$2`, owner, now).Scan(&count); err != nil {
		return Approval{}, "", ErrUnavailable
	}
	// Counting completed/rejected requests also bounds notification spam.
	if count >= 5 {
		return Approval{}, "", ErrLimit
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO mcp_approvals(id,owner,identity,name,secret_hash,status,ttl_ns,scopes,created_at,expires_at) VALUES($1,$2,$3,$4,$5,'pending',$6,$7,$8,$9)`, a.ID, owner, identity, name, hashToken(secret), int64(ttl), pq.Array(a.Scopes), now, a.ExpiresAt)
	if err != nil {
		return Approval{}, "", ErrUnavailable
	}
	if err = tx.Commit(); err != nil {
		return Approval{}, "", ErrUnavailable
	}
	return a, secret, nil
}

func (r *PostgresStore) BindApprovalMessage(ctx context.Context, id, owner string, chat int64, message int) error {
	result, err := r.db.ExecContext(ctx, `UPDATE mcp_approvals SET chat_id=$3,message_id=$4 WHERE id=$1 AND owner=$2 AND status='pending' AND chat_id=0 AND message_id=0 AND expires_at>now()`, id, owner, chat, message)
	return changedApproval(result, err)
}

func (s *Service) DecideApproval(ctx context.Context, id, owner string, chat int64, message int, approved bool) error {
	r, ok := s.store.(*PostgresStore)
	if !ok {
		return ErrUnavailable
	}
	if err := s.userAllowed(ctx, owner); err != nil {
		return err
	}
	status := "rejected"
	if approved {
		status = "approved"
	}
	result, err := r.db.ExecContext(ctx, `UPDATE mcp_approvals SET status=$5,decided_at=$6 WHERE id=$1 AND owner=$2 AND chat_id=$3 AND message_id=$4 AND chat_id<>0 AND message_id<>0 AND status='pending' AND expires_at>$6`, id, owner, chat, message, status, s.now().UTC())
	return changedApproval(result, err)
}

func changedApproval(result sql.Result, err error) error {
	if err != nil {
		return ErrUnavailable
	}
	n, err := result.RowsAffected()
	if err != nil {
		return ErrUnavailable
	}
	if n != 1 {
		return ErrForbidden
	}
	return nil
}

func scanApproval(row credentialScanner) (Approval, string, error) {
	var a Approval
	var secret string
	var ttl int64
	var scopes pq.StringArray
	err := row.Scan(&a.ID, &a.Owner, &a.Identity, &a.Name, &secret, &a.Status, &ttl, &scopes, &a.ExpiresAt, &a.ChatID, &a.MessageID, &a.CredentialID)
	a.TTL = time.Duration(ttl)
	a.Scopes = []string(scopes)
	return a, secret, err
}

const approvalColumns = `id,owner,identity,name,secret_hash,status,ttl_ns,scopes,expires_at,chat_id,message_id,credential_id`

func (s *Service) ApprovalStatus(ctx context.Context, id, owner, identity, secret string) (Approval, error) {
	r, ok := s.store.(*PostgresStore)
	if !ok {
		return Approval{}, ErrUnavailable
	}
	if err := s.userAllowed(ctx, owner); err != nil {
		return Approval{}, err
	}
	a, hash, err := scanApproval(r.db.QueryRowContext(ctx, `SELECT `+approvalColumns+` FROM mcp_approvals WHERE id=$1 AND owner=$2 AND identity=$3`, id, owner, identity))
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, ErrForbidden
	}
	if err != nil {
		return Approval{}, ErrUnavailable
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(hashToken(secret))) != 1 {
		return Approval{}, ErrForbidden
	}
	if !a.ExpiresAt.After(s.now()) && (a.Status == "pending" || a.Status == "approved") {
		a.Status = "expired"
	}
	return a, nil
}

// ConsumeApproval commits the one-time receipt and token hash in one transaction.
// A failed/uncertain HTTP delivery must be recovered by revoking, never reissuing.
func (s *Service) ConsumeApproval(ctx context.Context, id, owner, identity, secret string) (Issued, error) {
	r, ok := s.store.(*PostgresStore)
	if !ok {
		return Issued{}, ErrUnavailable
	}
	if err := s.userAllowed(ctx, owner); err != nil {
		return Issued{}, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Issued{}, ErrUnavailable
	}
	defer tx.Rollback()
	a, hash, err := scanApproval(tx.QueryRowContext(ctx, `SELECT `+approvalColumns+` FROM mcp_approvals WHERE id=$1 AND owner=$2 AND identity=$3 FOR UPDATE`, id, owner, identity))
	if errors.Is(err, sql.ErrNoRows) {
		return Issued{}, ErrForbidden
	}
	if err != nil {
		return Issued{}, ErrUnavailable
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(hashToken(secret))) != 1 || a.Status != "approved" || !a.ExpiresAt.After(s.now()) {
		return Issued{}, ErrForbidden
	}
	copyService := *s
	copyService.store = approvalTransaction{Store: r, tx: tx}
	// Owner verification ran before opening the transaction; do not acquire a second host connection while holding it.
	issued, err := copyService.issueFor(ctx, owner, a.Name, a.TTL, a.Scopes, false)
	if err != nil {
		return Issued{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE mcp_approvals SET status='consumed',credential_id=$2 WHERE id=$1`, id, issued.Record.ID)
	if err != nil {
		return Issued{}, ErrUnavailable
	}
	if err = tx.Commit(); err != nil {
		return Issued{}, ErrUnavailable
	}
	return issued, nil
}

type approvalTransaction struct {
	Store
	tx *sql.Tx
}

func (r approvalTransaction) CountActive(ctx context.Context, owner string, now time.Time) (int, error) {
	var n int
	err := r.tx.QueryRowContext(ctx, `SELECT count(*) FROM mcp_credentials WHERE owner=$1 AND revoked_at IS NULL AND expires_at>$2`, owner, now).Scan(&n)
	return n, err
}
func (r approvalTransaction) Insert(ctx context.Context, rec Record, hash string) error {
	return insertCredential(ctx, r.tx, rec, hash)
}

func (s *Service) CancelApproval(ctx context.Context, id, owner, identity, secret string) error {
	r, ok := s.store.(*PostgresStore)
	if !ok {
		return ErrUnavailable
	}
	if err := s.userAllowed(ctx, owner); err != nil {
		return err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrUnavailable
	}
	defer tx.Rollback()
	a, hash, err := scanApproval(tx.QueryRowContext(ctx, `SELECT `+approvalColumns+` FROM mcp_approvals WHERE id=$1 AND owner=$2 AND identity=$3 FOR UPDATE`, id, owner, identity))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return ErrUnavailable
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(hashToken(secret))) != 1 {
		return ErrForbidden
	}
	if a.CredentialID != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE mcp_credentials SET revoked_at=$3 WHERE id=$1 AND owner=$2 AND revoked_at IS NULL`, a.CredentialID, owner, s.now().UTC()); err != nil {
			return ErrUnavailable
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE mcp_approvals SET status='cancelled' WHERE id=$1`, id); err != nil {
		return ErrUnavailable
	}
	if err = tx.Commit(); err != nil {
		return ErrUnavailable
	}
	return nil
}
