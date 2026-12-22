package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/ghiac/agentize/model"
)

const fileGrantsSchema = `
CREATE TABLE IF NOT EXISTS file_grants (
 grant_id TEXT PRIMARY KEY,
 owner_user_id TEXT NOT NULL,
 file_id TEXT NOT NULL,
 grantee_user_id TEXT NOT NULL,
 reason TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL,
 ticket_id TEXT NOT NULL DEFAULT '',
 created_at BIGINT NOT NULL,
 revoked_at BIGINT NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS idx_file_grants_owner_file ON file_grants(owner_user_id, file_id);
CREATE INDEX IF NOT EXISTS idx_file_grants_grantee ON file_grants(grantee_user_id);
`

func newGrantID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func scanFileGrant(scanner interface{ Scan(dest ...interface{}) error }) (*model.FileGrant, error) {
	grant := &model.FileGrant{}
	var created, revoked int64
	if err := scanner.Scan(&grant.GrantID, &grant.OwnerUserID, &grant.FileID, &grant.GranteeUserID, &grant.Reason, &grant.Source, &grant.TicketID, &created, &revoked); err != nil {
		return nil, err
	}
	grant.CreatedAt = time.Unix(created, 0).UTC()
	if revoked > 0 {
		grant.RevokedAt = time.Unix(revoked, 0).UTC()
	}
	return grant, nil
}

func validFileGrant(grant *model.FileGrant) bool {
	return grant != nil && strings.TrimSpace(grant.OwnerUserID) != "" && strings.TrimSpace(grant.FileID) != "" && strings.TrimSpace(grant.GranteeUserID) != "" && grant.OwnerUserID != grant.GranteeUserID && strings.TrimSpace(grant.Source) != ""
}

func (s *SQLiteStore) PutFileGrant(grant *model.FileGrant) error {
	if !validFileGrant(grant) {
		return fmt.Errorf("invalid file grant")
	}
	if grant.CreatedAt.IsZero() {
		grant.CreatedAt = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, err := s.getActiveFileGrantLocked(grant.OwnerUserID, grant.FileID, grant.GranteeUserID)
	if err != nil {
		return err
	}
	if existing != nil {
		grant.GrantID = existing.GrantID
		grant.CreatedAt = existing.CreatedAt
		_, err = s.execWrite(`UPDATE file_grants SET reason=?, source=?, ticket_id=? WHERE grant_id=? AND revoked_at=0`, grant.Reason, grant.Source, grant.TicketID, grant.GrantID)
		return err
	}
	if grant.GrantID == "" {
		id, err := newGrantID()
		if err != nil {
			return err
		}
		grant.GrantID = id
	}
	_, err = s.execWrite(`INSERT INTO file_grants (grant_id, owner_user_id, file_id, grantee_user_id, reason, source, ticket_id, created_at, revoked_at) VALUES (?,?,?,?,?,?,?,?,0)`,
		grant.GrantID, grant.OwnerUserID, grant.FileID, grant.GranteeUserID, grant.Reason, grant.Source, grant.TicketID, grant.CreatedAt.Unix())
	return err
}

func (s *SQLiteStore) getActiveFileGrantLocked(owner, fileID, grantee string) (*model.FileGrant, error) {
	row := s.db.QueryRow(`SELECT grant_id, owner_user_id, file_id, grantee_user_id, reason, source, ticket_id, created_at, revoked_at FROM file_grants WHERE owner_user_id=? AND file_id=? AND grantee_user_id=? AND revoked_at=0`, owner, fileID, grantee)
	grant, err := scanFileGrant(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return grant, err
}

func (s *SQLiteStore) GetFileGrant(grantID string) (*model.FileGrant, error) {
	if strings.TrimSpace(grantID) == "" {
		return nil, nil
	}
	row := s.db.QueryRow(`SELECT grant_id, owner_user_id, file_id, grantee_user_id, reason, source, ticket_id, created_at, revoked_at FROM file_grants WHERE grant_id=?`, grantID)
	grant, err := scanFileGrant(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return grant, err
}

func (s *SQLiteStore) GetActiveFileGrant(owner, fileID, grantee string) (*model.FileGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getActiveFileGrantLocked(owner, fileID, grantee)
}

func (s *SQLiteStore) ListFileGrantsByOwnerFile(owner, fileID string) ([]*model.FileGrant, error) {
	rows, err := s.db.Query(`SELECT grant_id, owner_user_id, file_id, grantee_user_id, reason, source, ticket_id, created_at, revoked_at FROM file_grants WHERE owner_user_id=? AND file_id=? AND revoked_at=0 ORDER BY created_at`, owner, fileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFileGrants(rows)
}

func (s *SQLiteStore) ListFileGrantsByGrantee(grantee string) ([]*model.FileGrant, error) {
	rows, err := s.db.Query(`SELECT grant_id, owner_user_id, file_id, grantee_user_id, reason, source, ticket_id, created_at, revoked_at FROM file_grants WHERE grantee_user_id=? AND revoked_at=0 ORDER BY created_at`, grantee)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFileGrants(rows)
}

func scanFileGrants(rows *sql.Rows) ([]*model.FileGrant, error) {
	var out []*model.FileGrant
	for rows.Next() {
		grant, err := scanFileGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, grant)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) RevokeFileGrant(grantID, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.execWrite(`UPDATE file_grants SET revoked_at=? WHERE grant_id=? AND owner_user_id=? AND revoked_at=0`, time.Now().Unix(), grantID, owner)
	return err
}

func (s *SQLiteStore) RevokeFileGrantsForFile(owner, fileID string) error {
	_, err := s.execWrite(`UPDATE file_grants SET revoked_at=? WHERE owner_user_id=? AND file_id=? AND revoked_at=0`, time.Now().Unix(), owner, fileID)
	return err
}

func (s *SQLiteStore) RevokeTicketFileGrants(owner, fileID, ticketID string) error {
	_, err := s.execWrite(`UPDATE file_grants SET revoked_at=? WHERE owner_user_id=? AND file_id=? AND ticket_id=? AND source=? AND revoked_at=0`, time.Now().Unix(), owner, fileID, ticketID, model.FileGrantSourceTicket)
	return err
}

func (s *DBStore) PutFileGrant(grant *model.FileGrant) error { return s.sqliteStore.PutFileGrant(grant) }
func (s *DBStore) GetFileGrant(grantID string) (*model.FileGrant, error) {
	return s.sqliteStore.GetFileGrant(grantID)
}
func (s *DBStore) GetActiveFileGrant(owner, fileID, grantee string) (*model.FileGrant, error) {
	return s.sqliteStore.GetActiveFileGrant(owner, fileID, grantee)
}
func (s *DBStore) ListFileGrantsByOwnerFile(owner, fileID string) ([]*model.FileGrant, error) {
	return s.sqliteStore.ListFileGrantsByOwnerFile(owner, fileID)
}
func (s *DBStore) ListFileGrantsByGrantee(grantee string) ([]*model.FileGrant, error) {
	return s.sqliteStore.ListFileGrantsByGrantee(grantee)
}
func (s *DBStore) RevokeFileGrant(grantID, owner string) error {
	return s.sqliteStore.RevokeFileGrant(grantID, owner)
}
func (s *DBStore) RevokeFileGrantsForFile(owner, fileID string) error {
	return s.sqliteStore.RevokeFileGrantsForFile(owner, fileID)
}
func (s *DBStore) RevokeTicketFileGrants(owner, fileID, ticketID string) error {
	return s.sqliteStore.RevokeTicketFileGrants(owner, fileID, ticketID)
}
