package knowledge

import (
	"context"
	"testing"
)

func TestRepositoryReadsEffectiveWorkerState(t *testing.T) {
	worker, err := NewWorker("messaging", State{Nodes: map[string]Node{
		"root": {Path: "root", Content: "static"},
	}}, NewMemoryEventStore())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Apply(context.Background(), Command{Type: CreateNode, Path: "root/messaging", Node: Node{Title: "Messaging"}, Expected: 0}); err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(worker)
	if err != nil {
		t.Fatal(err)
	}
	node, err := repository.LoadNodeFresh("root/messaging")
	if err != nil || node.Title != "Messaging" {
		t.Fatalf("unexpected effective node: node=%+v err=%v", node, err)
	}
	children, err := repository.GetChildren("root")
	if err != nil || len(children) != 1 || children[0] != "root/messaging" {
		t.Fatalf("unexpected children: %v %v", children, err)
	}
}

func TestRepositoryRejectsUnknownAndTraversalPaths(t *testing.T) {
	repository, err := NewRepository(&Worker{state: map[string]Node{"root": {Path: "root"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, nodePath := range []string{"root/missing", "../root", "/root"} {
		if _, err := repository.LoadNode(nodePath); err == nil {
			t.Fatalf("path accepted: %s", nodePath)
		}
	}
}
