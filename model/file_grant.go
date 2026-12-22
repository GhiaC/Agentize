package model

import "time"

const (
	FileGrantSourceManual = "manual"
	FileGrantSourceAI     = "ai"
	FileGrantSourceTicket = "ticket"
)

// FileGrant is an owner-issued read/download permission for one file.
// File IDs are unique per owner, so lookups always carry OwnerUserID.
type FileGrant struct {
	GrantID       string    `json:"grant_id"`
	OwnerUserID   string    `json:"owner_user_id"`
	FileID        string    `json:"file_id"`
	GranteeUserID string    `json:"grantee_user_id"`
	Reason        string    `json:"reason,omitempty"`
	Source        string    `json:"source"`
	TicketID      string    `json:"ticket_id,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	RevokedAt     time.Time `json:"revoked_at,omitempty"`
}

func (g *FileGrant) Active() bool {
	return g != nil && g.RevokedAt.IsZero()
}
