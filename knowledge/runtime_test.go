package knowledge

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRuntimeLoadsBaselineThenReplays(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "root"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "root", "node.md"), []byte("static root"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewMemoryEventStore()
	runtime, err := OpenRuntime(RuntimeOptions{TreeID: "infra_knowledge", BaselinePath: root, Store: store, MutationEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Apply(t.Context(), Command{Type: UpdateNode, Path: "root", Content: "event root", Expected: 0}); err != nil {
		t.Fatal(err)
	}
	restarted, err := OpenRuntime(RuntimeOptions{TreeID: "infra_knowledge", BaselinePath: root, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	node, err := restarted.Repository().LoadNode("root")
	if err != nil || node.Content != "event root" {
		t.Fatalf("replayed content = %+v %v", node, err)
	}
}

func TestRuntimeReloadFailureMarksProjectionUnhealthy(t *testing.T) {
	runtime, err := OpenRuntime(RuntimeOptions{
		TreeID:          "infra_knowledge",
		Store:           NewMemoryEventStore(),
		MutationEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.worker.state["root"] = Node{Path: "root", Content: "root"}
	runtime.SetReloader(reloadFunc(func() error { return os.ErrInvalid }))
	if _, err := runtime.Apply(t.Context(), Command{Type: CreateNode, Path: "root/a", Node: Node{Title: "A"}, Expected: 0}); err == nil {
		t.Fatal("reload failure was reported as success")
	}
	if runtime.ProjectionHealth() != "reload_failed" {
		t.Fatalf("health = %s", runtime.ProjectionHealth())
	}
	if _, err := runtime.Repository().LoadNode("root/a"); err != nil {
		t.Fatal("applied event disappeared after reload failure")
	}
}
