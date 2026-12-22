package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/ghiac/agentize/filestore"
	"github.com/ghiac/agentize/model"
	"github.com/ghiac/agentize/store"
)

func TestManageFilesShareReadAndDenyMutation(t *testing.T) {
	st, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fs, err := filestore.NewLocalFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	eng := &Engine{Sessions: st, Files: fs}
	owner, err := eng.CreateConversation(CreateConversationInput{UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateConversation(CreateConversationInput{UserID: "bob"}); err != nil {
		t.Fatal(err)
	}
	file, err := eng.RecordUserFileInSession("alice", owner.SessionID, "notes.txt", "text/plain", model.FileSourceUploaded, []byte("shared notes"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.GrantUserFile("alice", file.FileID, "bob", "ticket:1", model.FileGrantSourceTicket, "1"); err != nil {
		t.Fatal(err)
	}
	text, _ := eng.manageFilesRead("bob", map[string]interface{}{"file_id": file.FileID})
	if !strings.Contains(text, "shared notes") {
		t.Fatalf("grantee could not read: %s", text)
	}
	if _, err := eng.manageFilesEdit("bob", map[string]interface{}{"file_id": file.FileID, "content": "hack"}); err == nil {
		t.Fatal("grantee edited a shared file")
	}
	if _, err := eng.manageFilesShare("bob", map[string]interface{}{"file_id": file.FileID, "grantee_user_id": "carol"}); err == nil {
		t.Fatal("grantee re-shared a file")
	}
	listed, err := eng.manageFilesList("bob", nil)
	if err != nil || !strings.Contains(listed, "shared_from=alice") {
		t.Fatalf("shared list: %s %v", listed, err)
	}
	if err := eng.RevokeUserFileGrant("alice", file.FileID, "bob"); err != nil {
		t.Fatal(err)
	}
	denied, _ := eng.manageFilesRead("bob", map[string]interface{}{"file_id": file.FileID})
	if strings.Contains(denied, "shared notes") {
		t.Fatal("revoked grant still readable")
	}
}
