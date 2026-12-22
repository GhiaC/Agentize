package filemanager

import (
	"context"
	"fmt"
	"strings"

	"github.com/ghiac/agentize/model"
)

func (s *ChatService) readableFile(userID, fileID, ownerHint string) (*model.UserFile, error) {
	if s == nil || s.Store == nil {
		return nil, fmt.Errorf("file manager is unavailable")
	}
	userID = strings.TrimSpace(userID)
	fileID = strings.TrimSpace(fileID)
	ownerHint = strings.TrimSpace(ownerHint)
	if userID == "" || fileID == "" {
		return nil, fmt.Errorf("file is unavailable")
	}
	if ownerHint == "" || ownerHint == userID {
		file, err := s.Store.GetUserFileForUser(userID, fileID)
		if err != nil {
			return nil, err
		}
		if file != nil {
			return file, nil
		}
		if ownerHint == userID {
			return nil, fmt.Errorf("file is unavailable")
		}
	}
	grants, err := s.Store.ListFileGrantsByGrantee(userID)
	if err != nil {
		return nil, err
	}
	var match *model.FileGrant
	for _, grant := range grants {
		if grant == nil || !grant.Active() || grant.FileID != fileID {
			continue
		}
		if ownerHint != "" && grant.OwnerUserID != ownerHint {
			continue
		}
		if match != nil && match.OwnerUserID != grant.OwnerUserID {
			return nil, fmt.Errorf("owner_user_id is required for this shared file")
		}
		match = grant
	}
	if match == nil {
		return nil, fmt.Errorf("file is unavailable")
	}
	file, err := s.Store.GetUserFileForUser(match.OwnerUserID, match.FileID)
	if err != nil || file == nil {
		return nil, fmt.Errorf("file is unavailable")
	}
	return file, nil
}

func (s *ChatService) SendGranted(ctx context.Context, granteeUserID, grantID, key string, sender FileSender) (DeliveryResult, error) {
	result := DeliveryResult{State: "failed"}
	grant, err := s.Store.GetFileGrant(grantID)
	if err != nil || grant == nil || !grant.Active() || grant.GranteeUserID != granteeUserID {
		return result, fmt.Errorf("file is unavailable")
	}
	file, err := s.Store.GetUserFileForUser(grant.OwnerUserID, grant.FileID)
	if err != nil || file == nil || file.MIMEType == FolderMIME {
		return result, fmt.Errorf("file is unavailable")
	}
	result.FileID = file.FileID
	return s.sendResolved(ctx, granteeUserID, ChatScope{UserID: granteeUserID}, key, file, sender)
}
