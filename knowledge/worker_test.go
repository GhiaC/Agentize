package knowledge

import (
	"context"
	"testing"

	"github.com/ghiac/agentize/model"
)

func TestWorkerLoadsBaselineThenReplaysEvents(t *testing.T) {
	store := NewMemoryEventStore()
	worker, err := NewWorker("messaging", State{Nodes: map[string]Node{
		"root": {Path: "root", Content: "static root"},
	}}, store)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := worker.Apply(ctx, Command{Type: CreateNode, Path: "root/messaging", Node: Node{Title: "Messaging"}, Expected: 0, IdempotencyKey: "create-messaging"}); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Apply(ctx, Command{Type: UpdateNode, Path: "root", Content: "event root", Expected: 1, IdempotencyKey: "update-root"}); err != nil {
		t.Fatal(err)
	}
	if err := worker.Replay(ctx); err != nil {
		t.Fatal(err)
	}
	state := worker.State()
	if state.Nodes["root"].Content != "event root" {
		t.Fatalf("event was not applied after baseline: %#v", state.Nodes["root"])
	}
	if state.Nodes["root/messaging"].Title != "Messaging" {
		t.Fatalf("created node missing: %#v", state.Nodes)
	}
	if state.AppliedSequence != 2 {
		t.Fatalf("sequence = %d, want 2", state.AppliedSequence)
	}
}

func TestWorkerStartsWithEmptyBaseline(t *testing.T) {
	worker, err := NewWorker("empty", State{Nodes: map[string]Node{}}, NewMemoryEventStore())
	if err != nil {
		t.Fatal(err)
	}
	if len(worker.State().Nodes) != 0 {
		t.Fatal("empty baseline unexpectedly contains nodes")
	}
	if _, err := worker.Apply(context.Background(), Command{Type: CreateNode, Path: "root/child", Expected: 0}); err == nil {
		t.Fatal("created a child without a root baseline")
	}
}

func TestWorkerRejectsSequenceConflictAndDuplicateIdempotency(t *testing.T) {
	worker, err := NewWorker("test", State{Nodes: map[string]Node{"root": {Path: "root"}}}, NewMemoryEventStore())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := worker.Apply(ctx, Command{Type: CreateNode, Path: "root/a", Expected: 0, IdempotencyKey: "same"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := worker.Apply(ctx, Command{Type: CreateNode, Path: "root/a", Expected: 0, IdempotencyKey: "same"})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || worker.State().AppliedSequence != 1 {
		t.Fatalf("idempotency failed: first=%+v second=%+v state=%+v", first, second, worker.State())
	}
	if _, err := worker.Apply(ctx, Command{Type: CreateNode, Path: "root/b", Expected: 0}); err == nil {
		t.Fatal("stale sequence was accepted")
	}
}

func TestWorkerRejectsInvalidPathsAndMoveCycles(t *testing.T) {
	worker, err := NewWorker("test", State{Nodes: map[string]Node{
		"root":       {Path: "root"},
		"root/a":     {Path: "root/a"},
		"root/a/b":   {Path: "root/a/b"},
		"root/other": {Path: "root/other"},
	}}, NewMemoryEventStore())
	if err != nil {
		t.Fatal(err)
	}
	cases := []Command{
		{Type: CreateNode, Path: "../escape", Expected: 0},
		{Type: CreateNode, Path: "/root/absolute", Expected: 0},
		{Type: CreateNode, Path: "root\\escape", Expected: 0},
		{Type: MoveNode, Path: "root/a", Parent: "root/a/b", Expected: 0},
	}
	for _, command := range cases {
		if _, err := worker.Apply(context.Background(), command); err == nil {
			t.Fatalf("invalid command accepted: %+v", command)
		}
	}
}

func TestWorkerDeleteRemovesSubtree(t *testing.T) {
	worker, err := NewWorker("test", State{Nodes: map[string]Node{
		"root":       {Path: "root"},
		"root/a":     {Path: "root/a"},
		"root/a/b":   {Path: "root/a/b"},
		"root/other": {Path: "root/other"},
	}}, NewMemoryEventStore())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Apply(context.Background(), Command{Type: DeleteNode, Path: "root/a", Expected: 0}); err != nil {
		t.Fatal(err)
	}
	state := worker.State()
	if _, ok := state.Nodes["root/a"]; ok {
		t.Fatal("deleted node remains")
	}
	if _, ok := state.Nodes["root/a/b"]; ok {
		t.Fatal("deleted subtree remains")
	}
	if _, ok := state.Nodes["root/other"]; !ok {
		t.Fatal("unrelated node was deleted")
	}
}

func TestWorkerRejectsCorruptEventOnReplay(t *testing.T) {
	store := NewMemoryEventStore()
	worker, err := NewWorker("test", State{Nodes: map[string]Node{"root": {Path: "root"}}}, store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Apply(context.Background(), Command{Type: CreateNode, Path: "root/a", Node: Node{Tools: []model.Tool{{Name: "known"}}}, Expected: 0}); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.events["test"][0].Payload[0] ^= 1
	store.mu.Unlock()
	if err := worker.Replay(context.Background()); err == nil {
		t.Fatal("corrupt event was replayed")
	}
}
