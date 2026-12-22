package filemanager

import (
	"fmt"
	"sort"

	"github.com/ghiac/agentize/model"
)

type PathStore interface {
	GetAllUserFiles() ([]*model.UserFile, error)
	PutUserFile(*model.UserFile) error
}

// FlattenChatFilePaths rewrites legacy nested chat/session upload and generated
// paths into one folder per conversation. Byte keys are unchanged.
func FlattenChatFilePaths(store PathStore) error {
	if store == nil {
		return fmt.Errorf("file path store is unavailable")
	}
	files, err := store.GetAllUserFiles()
	if err != nil {
		return err
	}
	byUser := map[string][]*model.UserFile{}
	for _, file := range files {
		if file == nil || file.UserID == "" {
			continue
		}
		byUser[file.UserID] = append(byUser[file.UserID], file)
	}
	for _, userFiles := range byUser {
		sort.SliceStable(userFiles, func(i, j int) bool {
			if userFiles[i].CreatedAt.Equal(userFiles[j].CreatedAt) {
				return userFiles[i].FileID < userFiles[j].FileID
			}
			return userFiles[i].CreatedAt.Before(userFiles[j].CreatedAt)
		})
		occupied := OccupiedNames(userFiles)
		for _, file := range userFiles {
			next, changed := FlattenedChatPath(file.Name, occupied)
			if !changed || next == file.Name {
				continue
			}
			delete(occupied, file.Name)
			occupied[next] = struct{}{}
			file.Name = next
			if err := store.PutUserFile(file); err != nil {
				return err
			}
		}
	}
	return nil
}
