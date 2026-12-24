package knowledge

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadBaselineMissingDirectoryIsEmpty(t *testing.T) {
	state, err := LoadBaseline(filepath.Join(t.TempDir(), "missing"))
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Nodes) != 0 || state.BaselineHash == "" {
		t.Fatalf("unexpected missing baseline: %+v", state)
	}
}

func TestLoadBaselineReadsStaticFilesBeforeWorkerEvents(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "root", "messaging"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "root", "node.md"), []byte("static root"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "root", "messaging", "node.yaml"), []byte("id: messaging\ntitle: Messaging\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "root", "messaging", "node.md"), []byte("static messaging"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseline, err := LoadBaseline(root)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker("messaging", baseline, NewMemoryEventStore())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Apply(t.Context(), Command{Type: UpdateNode, Path: "root/messaging", Content: "event messaging", Expected: 0}); err != nil {
		t.Fatal(err)
	}
	if worker.State().Nodes["root/messaging"].Content != "event messaging" {
		t.Fatal("event was not applied over static baseline")
	}
}

func TestLoadBaselineMalformedStaticFileFailsClosed(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "root"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "root", "tools.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBaseline(root); err == nil {
		t.Fatal("malformed static knowledge was accepted")
	}
}
