package knowledge

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ghiac/agentize/model"
)

func testRuntime(t *testing.T, mutation bool) *Runtime {
	t.Helper()
	runtime, err := OpenRuntime(RuntimeOptions{
		TreeID:          "infra_knowledge",
		Store:           NewMemoryEventStore(),
		MutationEnabled: mutation,
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.worker.baseline.Nodes["root"] = Node{Path: "root", Title: "Root", Content: "baseline root"}
	runtime.worker.state["root"] = Node{Path: "root", Title: "Root", Content: "baseline root"}
	runtime.worker.baseline.BaselineHash = baselineHash(runtime.worker.baseline.Nodes)
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime
}

func TestPublicMemoryReadTools(t *testing.T) {
	runtime := testRuntime(t, false)
	registry := model.NewFunctionRegistry()
	if err := RegisterTools(registry, runtime); err != nil {
		t.Fatal(err)
	}
	args := map[string]interface{}{"__user_id__": "user_1", "path": "root"}
	raw, err := registry.Execute(ToolGetNode, args)
	if err != nil {
		t.Fatal(err)
	}
	var node map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &node); err != nil {
		t.Fatal(err)
	}
	if node["content"] != "baseline root" || node["untrusted_content"] != true {
		t.Fatalf("unexpected node: %s", raw)
	}
	if _, err := registry.Execute(ToolRequestUpdateNode, map[string]interface{}{
		"__user_id__": "user_1", "path": "root", "content": "changed", "expected_sequence": 0,
	}); err == nil {
		t.Fatal("mutation succeeded while disabled")
	}
}

func TestPublicMemoryMutationAppliesAndReloads(t *testing.T) {
	runtime := testRuntime(t, true)
	reloads := 0
	runtime.SetReloader(reloadFunc(func() error {
		reloads++
		return nil
	}))
	registry := model.NewFunctionRegistry()
	if err := RegisterTools(registry, runtime); err != nil {
		t.Fatal(err)
	}
	raw, err := registry.Execute(ToolRequestCreateNode, map[string]interface{}{
		"__user_id__":       "user_1",
		"path":              "root/memory",
		"title":             "Memory",
		"content":           "public note",
		"expected_sequence": 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	var created map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	if created["status"] != "applied" || created["sequence"] != float64(1) {
		t.Fatalf("unexpected create result: %s", raw)
	}
	if reloads != 1 {
		t.Fatalf("reload count = %d", reloads)
	}
	node, err := runtime.Repository().LoadNodeFresh("root/memory")
	if err != nil || node.Content != "public note" {
		t.Fatalf("created node missing: %+v %v", node, err)
	}
	if _, err := registry.Execute(ToolRequestUpdateNode, map[string]interface{}{
		"__user_id__": "user_1", "path": "root/memory", "content": "updated", "expected_sequence": 0,
	}); err == nil {
		t.Fatal("stale sequence was accepted")
	}
}

func TestPublicMemoryMutationRequiresIdentityAndProtectsAdminNode(t *testing.T) {
	runtime := testRuntime(t, true)
	registry := model.NewFunctionRegistry()
	if err := RegisterTools(registry, runtime); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Execute(ToolGetTree, map[string]interface{}{}); err == nil {
		t.Fatal("missing identity was accepted")
	}
	if _, err := runtime.worker.Apply(context.Background(), Command{
		Type: CreateNode, Path: AdminNodePath, Node: Node{Title: "Admin"}, Expected: 0,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Execute(ToolRequestDeleteNode, map[string]interface{}{
		"__user_id__": "user_1", "path": AdminNodePath, "expected_sequence": 1,
	}); err == nil {
		t.Fatal("protected admin node was deleted")
	}
}

type reloadFunc func() error

func (f reloadFunc) Reload() error { return f() }
