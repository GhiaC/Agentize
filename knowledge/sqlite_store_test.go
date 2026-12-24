package knowledge

import (
	"context"
	"testing"
)

func TestSQLiteEventStorePersistsSequenceAndIdempotency(t *testing.T) {
	store, err := OpenSQLiteEventStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	worker, err := NewWorker("messaging", State{Nodes: map[string]Node{"root": {Path: "root"}}}, store)
	if err != nil {
		t.Fatal(err)
	}
	first, err := worker.Apply(context.Background(), Command{Type: CreateNode, Path: "root/a", Expected: 0, IdempotencyKey: "request-1"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := worker.Apply(context.Background(), Command{Type: CreateNode, Path: "root/a", Expected: 0, IdempotencyKey: "request-1"})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || second.Sequence != 1 {
		t.Fatalf("unexpected duplicate event: first=%+v second=%+v", first, second)
	}
	restarted, err := NewWorker("messaging", State{Nodes: map[string]Node{"root": {Path: "root"}}}, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Replay(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := restarted.State().Nodes["root/a"]; !ok {
		t.Fatal("persisted event was not replayed")
	}
}
