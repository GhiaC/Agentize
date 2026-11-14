package mcpauth

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghiac/agentize/toolruntime"
)

func openSQLiteLedger(t *testing.T, path string) (*sql.DB, *SQLStore) {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ledger, err := NewSQLiteStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err = ledger.InitApprovals(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db, ledger
}
func TestSQLiteApprovalRestartAndConcurrentConsumption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	db, ledger := openSQLiteLedger(t, path)
	users := dir{banned: map[string]bool{"101": false, "202": false}}
	svc, _ := NewWithScopes(ledger, users, []string{"tools:execute", "inference:execute"})
	ctx := t.Context()
	a, secret, err := svc.RequestApproval(ctx, "101", "alice", "Laptop", 4*time.Hour, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ConsumeApproval(ctx, a.ID, "101", "alice", secret); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unapproved request: %v", err)
	}
	if err = ledger.BindApprovalMessage(ctx, a.ID, "101", 101, 42); err != nil {
		t.Fatal(err)
	}
	if err = svc.DecideApproval(ctx, a.ID, "202", 101, 42, true); !errors.Is(err, ErrForbidden) {
		t.Fatal("another user approved")
	}
	if err = svc.DecideApproval(ctx, a.ID, "101", 101, 42, true); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, l2 := openSQLiteLedger(t, path)
	_, l3 := openSQLiteLedger(t, path)
	s2, _ := NewWithScopes(l2, users, []string{"tools:execute", "inference:execute"})
	s3, _ := NewWithScopes(l3, users, []string{"tools:execute", "inference:execute"})
	status, err := s2.ApprovalStatus(ctx, a.ID, "101", "alice", secret)
	if err != nil || status.Status != "approved" {
		t.Fatalf("lost approval after reopen: %v", err)
	}
	if _, err = s2.ConsumeApproval(ctx, a.ID, "101", "alice", "wrong"); !errors.Is(err, ErrForbidden) {
		t.Fatal("wrong secret accepted")
	}
	if _, err = s2.ConsumeApproval(ctx, a.ID, "101", "bob", secret); !errors.Is(err, ErrForbidden) {
		t.Fatal("wrong identity accepted")
	}
	var wg sync.WaitGroup
	tokens := make(chan Issued, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			service := s2
			if i%2 == 1 {
				service = s3
			}
			token, err := service.ConsumeApproval(context.Background(), a.ID, "101", "alice", secret)
			if err == nil {
				tokens <- token
			} else if !errors.Is(err, ErrForbidden) {
				t.Errorf("consume failed unexpectedly: %v", err)
			}
		}(i)
	}
	wg.Wait()
	close(tokens)
	if len(tokens) != 1 {
		t.Fatalf("issued %d times", len(tokens))
	}
	issued := <-tokens
	if issued.Record.ExpiresAt.Sub(issued.Record.CreatedAt) != 4*time.Hour {
		t.Fatal("incorrect lifetime")
	}
	if _, err = s2.Authenticate(ctx, issued.Token); err != nil {
		t.Fatalf("token unusable: %v", err)
	}
	var tokenHash, secretHash string
	if err = db2.QueryRow(`SELECT token_hash FROM mcp_credentials WHERE id=?`, issued.Record.ID).Scan(&tokenHash); err != nil {
		t.Fatal(err)
	}
	if err = db2.QueryRow(`SELECT secret_hash FROM mcp_approvals WHERE id=?`, a.ID).Scan(&secretHash); err != nil {
		t.Fatal(err)
	}
	if len(tokenHash) != 64 || len(secretHash) != 64 || tokenHash == issued.Token || secretHash == secret {
		t.Fatal("secrets not hashed")
	}
	if err = s2.CancelApproval(ctx, a.ID, "101", "alice", secret); err != nil {
		t.Fatal(err)
	}
	if _, err = s3.Authenticate(ctx, issued.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("cancellation did not revoke")
	}
}
func TestSQLiteCredentialLimitExpiryAndUsage(t *testing.T) {
	_, ledger := openSQLiteLedger(t, filepath.Join(t.TempDir(), "sessions.db"))
	svc, _ := NewWithScopes(ledger, dir{banned: map[string]bool{"101": false, "202": false}}, []string{"tools:execute"})
	var count atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.IssueFor(t.Context(), "101", "Laptop", 4*time.Hour, nil); err == nil {
				count.Add(1)
			} else if !errors.Is(err, ErrLimit) {
				t.Errorf("issuance: %v", err)
			}
		}()
	}
	wg.Wait()
	if count.Load() != 5 {
		t.Fatalf("issued %d credentials, want 5", count.Load())
	}
	now := time.Now().UTC()
	svc.now = func() time.Time { return now }
	issued, err := svc.IssueFor(t.Context(), "202", "Laptop", 4*time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := ledger.Begin(t.Context(), toolruntime.Admission{RequestID: "test-request", UserID: "202", CredentialID: issued.Record.ID, Tool: "read", ToolVersion: "1", CatalogVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err = receipt.Finish(t.Context(), "ok"); err != nil {
		t.Fatal(err)
	}
	if err = receipt.Finish(t.Context(), "ok"); err == nil {
		t.Fatal("duplicate completion accepted")
	}
	if err = ledger.RecordUsage(t.Context(), Usage{UserID: "202", CredentialID: issued.Record.ID, Tool: "read", Outcome: "ok", DurationMS: 12}); err != nil {
		t.Fatal(err)
	}
	summary, err := svc.Usage(t.Context(), "202", UsageQuery{})
	if err != nil || summary.Calls != 1 || summary.EventTotal != 1 || len(summary.Events) != 1 {
		t.Fatalf("usage did not persist: %+v %v", summary, err)
	}
	if summary.Events[0].CreatedAt.IsZero() {
		t.Fatal("missing usage time")
	}
	now = issued.Record.ExpiresAt
	if _, err = svc.Authenticate(t.Context(), issued.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("expired token accepted")
	}
}
