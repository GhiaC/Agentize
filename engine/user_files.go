package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/ghiac/agentize/filemanager"
	"github.com/ghiac/agentize/filestore"
	"github.com/ghiac/agentize/log"
	"github.com/ghiac/agentize/metrics"
	"github.com/ghiac/agentize/model"
)

// userFileStore is the subset of store methods used for user files. Engine.Sessions
// is the full store.Store, which always provides these, so userFiles() never fails;
// the interface is kept only to narrow the surface the file code depends on.
type userFileStore interface {
	PutUserFile(*model.UserFile) error
	GetUserFile(string) (*model.UserFile, error)
	GetUserFileForUser(userID, fileID string) (*model.UserFile, error)
	GetUserFilesByUser(string) ([]*model.UserFile, error)
	DeleteUserFile(string) error
	DeleteUserFileForUser(userID, fileID string) error
}

// userFiles returns the store narrowed to the user-file methods. The bool is
// always true (kept for call-site compatibility) because Engine.Sessions is a
// store.Store, which implements the full contract.
func (e *Engine) userFiles() (userFileStore, bool) {
	return e.Sessions, true
}

// ImageEditorFunc edits an image given an instruction, returning the edited
// image plus the model/token usage of the underlying image-model call (so the
// host can meter/bill it). It is pluggable so an application can wire any
// image-capable model/API. The implementation owns its own timeouts.
type ImageEditorFunc func(image []byte, mimeType, instruction string) (*model.ImageEditResult, error)

// SetFileStore enables the user-scoped file manager on this Engine and
// re-registers its built-in tool implementation. AgentManager uses this to
// share one byte store across all worker agents.
func (e *Engine) SetFileStore(fileStore filestore.FileStore) {
	if e == nil {
		return
	}
	e.Files = fileStore
	e.RegisterManageFilesTool()
}

// SetImageEditor wires the function used by the manage_files edit_image action.
func (e *Engine) SetImageEditor(editor ImageEditorFunc) {
	e.ImageEditor = editor
}

// RecordUserFile stores the given bytes via the FileStore and records the
// metadata in the database, returning the saved record. It is the single entry
// point shared by the upload path and the manage_files "save" action.
//
// source should be model.FileSourceUploaded for files the user sent, or
// model.FileSourceGenerated for files produced for the user.
func (e *Engine) RecordUserFile(sessionID, name, mimeType string, source model.FileSource, data []byte) (*model.UserFile, error) {
	return nil, fmt.Errorf("sessions %q is not unique; look up with user id", sessionID)
}

// RecordUserFileInSession stores bytes on the session owned by userID.
func (e *Engine) RecordUserFileInSession(userID, sessionID, name, mimeType string, source model.FileSource, data []byte) (*model.UserFile, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, fmt.Errorf("sessions %q is not unique; look up with user id", sessionID)
	}
	return e.recordUserFile(userID, sessionID, name, mimeType, source, "", data)
}

// RecordUserFileForUser records a file without making a host choose an engine
// session. Existing user sessions are preferred; a dedicated session is created
// only when the user has none. This is the entry point for user-facing file
// manager uploads and virtual folders.
func (e *Engine) RecordUserFileForUser(userID, name, mimeType string, source model.FileSource, data []byte) (*model.UserFile, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, fmt.Errorf("user id is required")
	}
	sessions, err := e.Sessions.List(userID)
	if err != nil {
		return nil, fmt.Errorf("failed to list user sessions: %w", err)
	}
	var sessionID string
	for _, session := range sessions {
		if session != nil && strings.TrimSpace(session.ParentSessionID) == "" {
			sessionID = session.SessionID
			break
		}
	}
	if sessionID == "" {
		session, createErr := e.CreateSession(userID)
		if createErr != nil {
			return nil, fmt.Errorf("failed to create file session: %w", createErr)
		}
		sessionID = session.SessionID
	}
	return e.recordUserFile(userID, sessionID, name, mimeType, source, "", data)
}

// recordUserFile is the core implementation; parentFileID links a derived file
// (e.g. an edited image) back to its original while keeping it independent.
// userID must be passed whenever it is known: numeric session ids are unique
// per user, and loadOwnedSession("", id) fail-closes when two users share the
// same number.
func (e *Engine) recordUserFile(userID, sessionID, name, mimeType string, source model.FileSource, parentFileID string, data []byte) (*model.UserFile, error) {
	if e.Files == nil {
		return nil, fmt.Errorf("file store not configured")
	}
	st, ok := e.userFiles()
	if !ok {
		return nil, fmt.Errorf("session store does not support user files")
	}

	session, err := e.loadOwnedSession(strings.TrimSpace(userID), sessionID)
	if err != nil {
		return nil, fmt.Errorf("failed to load session: %w", err)
	}

	if name == "" {
		name = "file"
	}
	if mimeType == "" {
		mimeType = detectMIME(name, data)
	}

	fileID, err := e.Sessions.NextUserFileID(context.Background(), session.UserID)
	if err != nil {
		return nil, err
	}

	details := filemanager.Inspect(data, mimeType)
	if conversation, err := e.Sessions.GetUserConversationBySession(userID, sessionID); err != nil {
		return nil, err
	} else if conversation != nil {
		details.ConversationID = conversation.ConversationID
		if source == model.FileSourceGenerated && !strings.HasPrefix(name, "chats/") {
			existing, listErr := st.GetUserFilesByUser(session.UserID)
			if listErr != nil {
				return nil, listErr
			}
			name = filemanager.UniquePath("chats/"+conversation.ConversationID, name, filemanager.OccupiedNames(existing))
		} else if source == model.FileSourceUploaded && !strings.Contains(name, "/") {
			existing, listErr := st.GetUserFilesByUser(session.UserID)
			if listErr != nil {
				return nil, listErr
			}
			folder := "sessions/" + sessionID
			if conversation != nil {
				folder = "chats/" + conversation.ConversationID
			}
			name = filemanager.UniquePath(folder, name, filemanager.OccupiedNames(existing))
		}
	}
	key := fmt.Sprintf("%s/%s-%s", session.UserID, fileID, sanitizeFileName(name))
	storageKey, err := e.Files.Save(key, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("failed to store file bytes: %w", err)
	}

	uf := &model.UserFile{
		FileID:       fileID,
		Details:      details,
		UserID:       session.UserID,
		SessionID:    sessionID,
		Name:         name,
		MIMEType:     mimeType,
		Size:         int64(len(data)),
		StorageKey:   storageKey,
		Source:       source,
		ParentFileID: parentFileID,
		CreatedAt:    time.Now(),
	}
	if err := st.PutUserFile(uf); err != nil {
		_ = e.Files.Delete(storageKey) // best-effort rollback of orphaned bytes
		return nil, fmt.Errorf("failed to record file metadata: %w", err)
	}
	metrics.FileBytes("stored", uf.Size)
	return uf, nil
}

// UpdateUserFileContent overwrites the bytes of an existing file in place and
// updates its size/MIME metadata. Used by the manage_files text "edit" action.
func (e *Engine) UpdateUserFileContent(fileID string, data []byte) (*model.UserFile, error) {
	if e.Files == nil {
		return nil, fmt.Errorf("file store not configured")
	}
	st, ok := e.userFiles()
	if !ok {
		return nil, fmt.Errorf("session store does not support user files")
	}
	meta, err := st.GetUserFile(fileID)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, fmt.Errorf("file not found: %s", fileID)
	}
	return e.updateOwnedFileContent(st, meta, data)
}

func (e *Engine) updateOwnedFileContent(st userFileStore, meta *model.UserFile, data []byte) (*model.UserFile, error) {
	if _, err := e.Files.Save(meta.StorageKey, bytes.NewReader(data)); err != nil {
		return nil, fmt.Errorf("failed to write file bytes: %w", err)
	}
	meta.Size = int64(len(data))
	details := filemanager.Inspect(data, meta.MIMEType)
	details.ConversationID = meta.Details.ConversationID
	details.IngestionKey = meta.Details.IngestionKey
	meta.Details = details
	if err := st.PutUserFile(meta); err != nil {
		return nil, fmt.Errorf("failed to update file metadata: %w", err)
	}
	return meta, nil
}

// UpdateUserFileContentForUser overwrites a file only when userID owns it.
func (e *Engine) UpdateUserFileContentForUser(userID, fileID string, data []byte) (*model.UserFile, error) {
	meta, errMsg := e.getOwnedFileMeta(userID, fileID)
	if errMsg != "" {
		return nil, fmt.Errorf("file not found: %s", fileID)
	}
	st, _ := e.userFiles()
	return e.updateOwnedFileContent(st, meta, data)
}

// MoveUserFileForUser changes the virtual user-visible path without moving the
// opaque storage object. name may contain slash-separated folder segments.
func (e *Engine) MoveUserFileForUser(userID, fileID, name string) (*model.UserFile, error) {
	meta, errMsg := e.getOwnedFileMeta(userID, fileID)
	if errMsg != "" {
		return nil, fmt.Errorf("file not found: %s", fileID)
	}
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if name == "" || strings.HasPrefix(name, "/") || name == ".." || strings.HasPrefix(name, "../") || strings.Contains(name, "/../") {
		return nil, fmt.Errorf("invalid file path")
	}
	meta.Name = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(name))), "./")
	st, _ := e.userFiles()
	if err := st.PutUserFile(meta); err != nil {
		return nil, fmt.Errorf("failed to update file path: %w", err)
	}
	return meta, nil
}

// DeleteUserFileForUser removes owned bytes and metadata. Ownership failures
// intentionally look identical to missing files.
func (e *Engine) DeleteUserFileForUser(userID, fileID string) error {
	meta, errMsg := e.getOwnedFileMeta(userID, fileID)
	if errMsg != "" {
		return fmt.Errorf("file not found: %s", fileID)
	}
	if e.Files != nil && meta.StorageKey != "" {
		if err := e.Files.Delete(meta.StorageKey); err != nil {
			return fmt.Errorf("failed to delete file bytes: %w", err)
		}
	}
	st, _ := e.userFiles()
	return st.DeleteUserFileForUser(userID, meta.FileID)
}

// EditImageFile edits the source image via the configured ImageEditor and saves
// the result as a NEW independent file linked to the original via ParentFileID.
// It also returns the editor's *model.ImageEditResult so the caller (the
// manage_files edit_image action) can attach the image-model usage to its
// billing/usage event.
func (e *Engine) EditImageFile(userID, sessionID, sourceFileID, instruction, name string) (*model.UserFile, *model.ImageEditResult, error) {
	if e.ImageEditor == nil {
		return nil, nil, fmt.Errorf("image editor not configured")
	}
	data, meta, err := e.ReadUserFileForUser(userID, sourceFileID)
	if err != nil {
		return nil, nil, err
	}
	log.Log.Infof("[Engine] 🎨 edit_image start | user=%s | source=%s (%s, %dB) | instruction=%q",
		meta.UserID, sourceFileID, meta.MIMEType, len(data), truncateForLog(instruction, 120))

	result, err := e.ImageEditor(data, meta.MIMEType, instruction)
	if err != nil {
		log.Log.Warnf("[Engine] ❌ edit_image failed | source=%s | err=%v", sourceFileID, err)
		return nil, nil, fmt.Errorf("image edit failed: %w", err)
	}
	if result == nil || len(result.Data) == 0 {
		log.Log.Warnf("[Engine] ❌ edit_image returned no image | source=%s", sourceFileID)
		return nil, nil, fmt.Errorf("image editor returned no image")
	}
	editedMIME := result.MIMEType
	if editedMIME == "" {
		editedMIME = meta.MIMEType
	}
	if name == "" {
		name = derivedImageName(meta.Name, editedMIME)
	}
	uf, err := e.recordUserFile(userID, sessionID, name, editedMIME, model.FileSourceGenerated, meta.FileID, result.Data)
	if err != nil {
		log.Log.Warnf("[Engine] ❌ edit_image save failed | source=%s | err=%v", sourceFileID, err)
		return nil, result, err
	}
	log.Log.Infof("[Engine] ✅ edit_image saved | source=%s → new=%s | %s | %dB (was %dB) | model=%s | tokens in=%d out=%d",
		sourceFileID, uf.FileID, uf.MIMEType, uf.Size, len(data), result.Model, result.InputTokens, result.OutputTokens)
	return uf, result, nil
}

// ReadUserFile returns the bytes and metadata for a file by ID.
func (e *Engine) ReadUserFile(fileID string) ([]byte, *model.UserFile, error) {
	if e.Files == nil {
		return nil, nil, fmt.Errorf("file store not configured")
	}
	st, ok := e.userFiles()
	if !ok {
		return nil, nil, fmt.Errorf("session store does not support user files")
	}

	meta, err := st.GetUserFile(fileID)
	if err != nil {
		return nil, nil, err
	}
	if meta == nil {
		return nil, nil, fmt.Errorf("file not found: %s", fileID)
	}

	return e.readStoredFile(meta)
}

func (e *Engine) readStoredFile(meta *model.UserFile) ([]byte, *model.UserFile, error) {
	if e.Files == nil {
		return nil, meta, fmt.Errorf("file store not configured")
	}
	rc, err := e.Files.Open(meta.StorageKey)
	if err != nil {
		return nil, meta, fmt.Errorf("failed to open file bytes: %w", err)
	}
	defer rc.Close()

	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, meta, fmt.Errorf("failed to read file bytes: %w", err)
	}
	metrics.FileBytes("read", int64(len(data)))
	return data, meta, nil
}

// ReadUserFileForUser returns a file only when it belongs to userID. It is the
// safe read path for user-facing HTTP/chat adapters; ReadUserFile remains the
// trusted operator/internal API.
func (e *Engine) ReadUserFileForUser(userID, fileID string) ([]byte, *model.UserFile, error) {
	meta, errMsg := e.getOwnedFileMeta(userID, fileID)
	if errMsg != "" {
		// Do not reveal whether a file owned by another user exists.
		return nil, nil, fmt.Errorf("file not found: %s", fileID)
	}
	return e.readStoredFile(meta)
}

// ListUserFiles returns all files owned by the user, newest first.
func (e *Engine) ListUserFiles(userID string) ([]*model.UserFile, error) {
	st, ok := e.userFiles()
	if !ok {
		return nil, fmt.Errorf("session store does not support user files")
	}
	return st.GetUserFilesByUser(userID)
}

// DeleteUserFileBytes removes the stored bytes for all of a user's files via the
// FileStore. Metadata rows are removed separately by the store's DeleteUserData;
// this prevents orphaned bytes from lingering after a user is purged. It is
// best-effort: individual deletion failures are aggregated and returned, but do
// not stop processing of the remaining files. No-op when no file store is set.
func (e *Engine) DeleteUserFileBytes(userID string) error {
	if e.Files == nil {
		return nil
	}
	files, err := e.ListUserFiles(userID)
	if err != nil {
		return err
	}
	var failures []string
	for _, f := range files {
		if err := e.Files.Delete(f.StorageKey); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", f.FileID, err))
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("failed to delete some file bytes: %s", strings.Join(failures, "; "))
	}
	return nil
}

// sanitizeFileName makes a filename safe to embed in a storage key: drops any
// directory components and replaces characters outside a small safe set.
func sanitizeFileName(name string) string {
	name = filepath.Base(name)
	name = strings.ReplaceAll(name, " ", "_")
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "file"
	}
	return out
}

// detectMIME derives a content type from the filename extension, falling back to
// sniffing the first bytes of content.
func detectMIME(name string, data []byte) string {
	if ext := filepath.Ext(name); ext != "" {
		if t := mime.TypeByExtension(ext); t != "" {
			return t
		}
	}
	if len(data) > 0 {
		return http.DetectContentType(data)
	}
	return "application/octet-stream"
}

// derivedImageName builds a name for an edited image based on the original.
func derivedImageName(originalName, editedMIME string) string {
	ext := filepath.Ext(originalName)
	base := strings.TrimSuffix(filepath.Base(originalName), ext)
	if base == "" {
		base = "image"
	}
	if exts, _ := mime.ExtensionsByType(editedMIME); len(exts) > 0 {
		ext = exts[0]
	}
	if ext == "" {
		ext = ".png"
	}
	return base + "-edited" + ext
}

// isTextMIME reports whether a MIME type is safe to render as text to the LLM.
func isTextMIME(mimeType string) bool {
	if strings.HasPrefix(mimeType, "text/") {
		return true
	}
	switch {
	case strings.Contains(mimeType, "json"),
		strings.Contains(mimeType, "xml"),
		strings.Contains(mimeType, "yaml"),
		strings.Contains(mimeType, "csv"),
		strings.Contains(mimeType, "javascript"),
		strings.Contains(mimeType, "x-www-form-urlencoded"):
		return true
	}
	return false
}

func (e *Engine) readToolFile(meta *model.UserFile) ([]byte, error) {
	if e.Files == nil {
		return nil, fmt.Errorf("file store is unavailable")
	}
	reader, err := e.Files.Open(meta.StorageKey)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, filemanager.MaxChatUploadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > filemanager.MaxChatUploadBytes {
		return nil, fmt.Errorf("file exceeds tool read limit")
	}
	return data, nil
}
