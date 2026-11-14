package mcpauth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestIssueForExactLifetime(t *testing.T) {
	svc, _ := NewWithScopes(&memStore{}, dir{banned: map[string]bool{"alice": false}}, []string{"tools:execute"})
	now := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	issued, err := svc.IssueFor(context.Background(), "alice", "Laptop", 4*time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if issued.Record.ExpiresAt.Sub(now) != 4*time.Hour {
		t.Fatal("incorrect expiry")
	}
	now = now.Add(4*time.Hour - time.Nanosecond)
	if _, err = svc.Authenticate(context.Background(), issued.Token); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Nanosecond)
	if _, err = svc.Authenticate(context.Background(), issued.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expiry accepted: %v", err)
	}
	for _, ttl := range []time.Duration{0, -1, 366 * 24 * time.Hour} {
		if _, err = svc.IssueFor(context.Background(), "alice", "Laptop", ttl, nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid duration accepted: %v", ttl)
		}
	}
}
