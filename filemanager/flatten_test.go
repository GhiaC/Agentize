package filemanager

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ghiac/agentize/model"
	"github.com/ghiac/agentize/store"
)

func TestFlattenChatFilePathsRewritesNestedNames(t *testing.T) {
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now()
	files := []*model.UserFile{
		{FileID: "1", UserID: "alice", SessionID: "s", Name: "chats/7/uploads/abcdabcdabcdabcdabcdabcd/notes.txt", StorageKey: "k1", Source: model.FileSourceUploaded, CreatedAt: now},
		{FileID: "2", UserID: "alice", SessionID: "s", Name: "chats/7/generated/2/notes.txt", StorageKey: "k2", Source: model.FileSourceGenerated, CreatedAt: now.Add(time.Second)},
		{FileID: "3", UserID: "alice", SessionID: "s", Name: "reports/keep.txt", StorageKey: "k3", Source: model.FileSourceUploaded, CreatedAt: now.Add(2 * time.Second)},
	}
	for _, file := range files {
		if err := st.PutUserFile(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := FlattenChatFilePaths(st); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetUserFilesByUser("alice")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, file := range got {
		names[file.FileID] = file.Name
		if file.StorageKey == "" {
			t.Fatal("storage key lost")
		}
	}
	if names["1"] != "chats/7/notes.txt" || names["2"] != "chats/7/notes (2).txt" || names["3"] != "reports/keep.txt" {
		t.Fatalf("rewritten names: %#v", names)
	}
	if err := FlattenChatFilePaths(st); err != nil {
		t.Fatal(err)
	}
	again, _ := st.GetUserFileForUser("alice", "1")
	if again.Name != "chats/7/notes.txt" {
		t.Fatal("flatten is not idempotent")
	}
}

func TestUniquePathAddsNumericSuffix(t *testing.T) {
	occupied := map[string]struct{}{"chats/1/notes.txt": {}}
	if got := UniquePath("chats/1", "notes.txt", occupied); got != "chats/1/notes (2).txt" {
		t.Fatalf("got %s", got)
	}
}
