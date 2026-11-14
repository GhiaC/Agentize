package mcpauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func approvalTestDB(t *testing.T) *sql.DB {
	t.Helper()
	if os.Getenv("MCP_TEST_POSTGRES") != "1" {
		t.Skip("set MCP_TEST_POSTGRES=1 for the temporary localhost PostgreSQL")
	}
	db, err := sql.Open("postgres", "host=127.0.0.1 port=55439 user=masoud dbname=postgres sslmode=disable")
	if err != nil {
		t.Fatal("open postgres failed")
	}
	schema := fmt.Sprintf("mcp_test_%d", time.Now().UnixNano())
	if _, err = db.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal("create schema failed")
	}
	scoped, err := sql.Open("postgres", "host=127.0.0.1 port=55439 user=masoud dbname=postgres sslmode=disable search_path="+schema)
	if err != nil {
		t.Fatal("open test schema failed")
	}
	t.Cleanup(func() { scoped.Close(); db.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); db.Close() })
	if _, err = scoped.Exec(PostgreSQLSchema); err != nil {
		t.Fatal(err)
	}
	return scoped
}
func TestPostgresApprovalSingleDelivery(t *testing.T) {
	db := approvalTestDB(t)
	ctx := context.Background()
	ledger := NewPostgresStore(db)
	if err := ledger.InitApprovals(ctx); err != nil {
		t.Fatal(err)
	}
	users := dir{banned: map[string]bool{"101": false, "202": false}}
	svc, _ := NewWithScopes(ledger, users, []string{"tools:execute", "inference:execute"})
	a, secret, err := svc.RequestApproval(ctx, "101", "alice", "Laptop", 4*time.Hour, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ConsumeApproval(ctx, a.ID, "101", "alice", secret); err == nil {
		t.Fatal("issued without approval")
	}
	if err = ledger.BindApprovalMessage(ctx, a.ID, "101", 101, 99); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		owner string
		chat  int64
		msg   int
	}{{"202", 101, 99}, {"101", 202, 99}, {"101", 101, 98}} {
		if err = svc.DecideApproval(ctx, a.ID, bad.owner, bad.chat, bad.msg, true); err == nil {
			t.Fatal("forged approval accepted")
		}
	}
	if err = svc.DecideApproval(ctx, a.ID, "101", 101, 99, true); err != nil {
		t.Fatal(err)
	}
	if err = svc.DecideApproval(ctx, a.ID, "101", 101, 99, true); err == nil {
		t.Fatal("replayed approval accepted")
	}
	if _, err = svc.ConsumeApproval(ctx, a.ID, "101", "bob", secret); err == nil {
		t.Fatal("different identity consumed")
	}
	if _, err = svc.ConsumeApproval(ctx, a.ID, "101", "alice", "wrong"); err == nil {
		t.Fatal("wrong secret consumed")
	}
	// Reconstructing the service models a restart after bot approval.
	svc, _ = NewWithScopes(ledger, users, []string{"tools:execute", "inference:execute"})
	var successes atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			issued, err := svc.ConsumeApproval(ctx, a.ID, "101", "alice", secret)
			if err != nil {
				return
			}
			successes.Add(1)
			if issued.Record.ExpiresAt.Sub(issued.Record.CreatedAt) != 4*time.Hour {
				t.Error("incorrect token TTL")
			}
			if _, err = svc.Authenticate(ctx, issued.Token); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatalf("successful deliveries=%d", successes.Load())
	}
	status, err := svc.ApprovalStatus(ctx, a.ID, "101", "alice", secret)
	if err != nil || status.Status != "consumed" || status.CredentialID == "" {
		t.Fatal("missing committed delivery")
	}
	if err = svc.Revoke(ctx, "101", status.CredentialID); err != nil {
		t.Fatal(err)
	}
	var count int
	db.QueryRow(`SELECT count(*) FROM mcp_credentials`).Scan(&count)
	if count != 1 {
		t.Fatal("duplicate token rows")
	}
}
func TestPostgresApprovalExpiryRejectionAndQuota(t *testing.T) {
	db := approvalTestDB(t)
	ctx := context.Background()
	ledger := NewPostgresStore(db)
	if err := ledger.InitApprovals(ctx); err != nil {
		t.Fatal(err)
	}
	svc, _ := NewWithScopes(ledger, dir{banned: map[string]bool{"101": false}}, []string{"tools:execute"})
	for i := 0; i < 5; i++ {
		a, secret, err := svc.RequestApproval(ctx, "101", "alice", "Laptop", time.Hour, 5*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		ledger.BindApprovalMessage(ctx, a.ID, "101", 101, 42)
		if i == 0 {
			if err = svc.DecideApproval(ctx, a.ID, "101", 101, 42, false); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err = db.Exec(`UPDATE mcp_approvals SET expires_at=now()-interval '1 second' WHERE id=$1`, a.ID); err != nil {
				t.Fatal(err)
			}
			if err = svc.DecideApproval(ctx, a.ID, "101", 101, 42, true); err == nil {
				t.Fatal("expired approval accepted")
			}
		}
		if _, err = svc.ConsumeApproval(ctx, a.ID, "101", "alice", secret); err == nil {
			t.Fatal("rejected/expired request issued")
		}
	}
}

func TestPostgresApprovalQuotaAndCancellation(t *testing.T) {
	db := approvalTestDB(t)
	ctx := context.Background()
	ledger := NewPostgresStore(db)
	if err := ledger.InitApprovals(ctx); err != nil {
		t.Fatal(err)
	}
	svc, _ := NewWithScopes(ledger, dir{banned: map[string]bool{"101": false}}, []string{"tools:execute"})
	var first Approval
	var firstSecret string
	for i := 0; i < 5; i++ {
		a, secret, err := svc.RequestApproval(ctx, "101", "alice", "Laptop", 4*time.Hour, 5*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first, firstSecret = a, secret
		}
	}
	if _, _, err := svc.RequestApproval(ctx, "101", "alice", "Laptop", 4*time.Hour, 5*time.Minute); !errors.Is(err, ErrLimit) {
		t.Fatal("approval rate limit was bypassed")
	}
	if err := ledger.BindApprovalMessage(ctx, first.ID, "101", 101, 42); err != nil {
		t.Fatal(err)
	}
	if err := svc.DecideApproval(ctx, first.ID, "101", 101, 42, true); err != nil {
		t.Fatal(err)
	}
	issued, err := svc.ConsumeApproval(ctx, first.ID, "101", "alice", firstSecret)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.CancelApproval(ctx, first.ID, "101", "alice", firstSecret); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Authenticate(ctx, issued.Token); err == nil {
		t.Fatal("cancellation did not revoke issued credential")
	}
	if _, err = svc.ConsumeApproval(ctx, first.ID, "101", "alice", firstSecret); err == nil {
		t.Fatal("cancelled request reissued")
	}
}
