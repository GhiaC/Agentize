package store

import (
	"fmt"
	"time"

	"github.com/ghiac/agentize/model"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type fileGrantDocument struct {
	ID            string    `bson:"_id"`
	OwnerUserID   string    `bson:"owner_user_id"`
	FileID        string    `bson:"file_id"`
	GranteeUserID string    `bson:"grantee_user_id"`
	Reason        string    `bson:"reason"`
	Source        string    `bson:"source"`
	TicketID      string    `bson:"ticket_id"`
	CreatedAt     time.Time `bson:"created_at"`
	RevokedAt     time.Time `bson:"revoked_at,omitempty"`
}

func grantFromDoc(doc fileGrantDocument) *model.FileGrant {
	return &model.FileGrant{GrantID: doc.ID, OwnerUserID: doc.OwnerUserID, FileID: doc.FileID, GranteeUserID: doc.GranteeUserID, Reason: doc.Reason, Source: doc.Source, TicketID: doc.TicketID, CreatedAt: doc.CreatedAt, RevokedAt: doc.RevokedAt}
}

func (s *MongoDBStore) PutFileGrant(grant *model.FileGrant) error {
	if !validFileGrant(grant) {
		return fmt.Errorf("invalid file grant")
	}
	ctx, cancel := s.opCtx()
	defer cancel()
	collection := s.database.Collection("file_grants")
	var existing fileGrantDocument
	err := collection.FindOne(ctx, bson.M{"owner_user_id": grant.OwnerUserID, "file_id": grant.FileID, "grantee_user_id": grant.GranteeUserID, "revoked_at": bson.M{"$exists": false}}).Decode(&existing)
	if err == nil {
		grant.GrantID = existing.ID
		grant.CreatedAt = existing.CreatedAt
		_, err = collection.UpdateOne(ctx, bson.M{"_id": existing.ID}, bson.M{"$set": bson.M{"reason": grant.Reason, "source": grant.Source, "ticket_id": grant.TicketID}})
		return err
	}
	if grant.GrantID == "" {
		id, idErr := newGrantID()
		if idErr != nil {
			return idErr
		}
		grant.GrantID = id
	}
	if grant.CreatedAt.IsZero() {
		grant.CreatedAt = time.Now().UTC()
	}
	_, err = collection.InsertOne(ctx, fileGrantDocument{ID: grant.GrantID, OwnerUserID: grant.OwnerUserID, FileID: grant.FileID, GranteeUserID: grant.GranteeUserID, Reason: grant.Reason, Source: grant.Source, TicketID: grant.TicketID, CreatedAt: grant.CreatedAt})
	return err
}

func (s *MongoDBStore) GetFileGrant(grantID string) (*model.FileGrant, error) {
	ctx, cancel := s.opCtx()
	defer cancel()
	var doc fileGrantDocument
	err := s.database.Collection("file_grants").FindOne(ctx, bson.M{"_id": grantID}).Decode(&doc)
	if err != nil {
		return nil, nil
	}
	return grantFromDoc(doc), nil
}

func (s *MongoDBStore) GetActiveFileGrant(owner, fileID, grantee string) (*model.FileGrant, error) {
	ctx, cancel := s.opCtx()
	defer cancel()
	var doc fileGrantDocument
	err := s.database.Collection("file_grants").FindOne(ctx, bson.M{"owner_user_id": owner, "file_id": fileID, "grantee_user_id": grantee, "revoked_at": bson.M{"$exists": false}}).Decode(&doc)
	if err != nil {
		return nil, nil
	}
	return grantFromDoc(doc), nil
}

func (s *MongoDBStore) listFileGrants(filter bson.M) ([]*model.FileGrant, error) {
	ctx, cancel := s.opCtx()
	defer cancel()
	cursor, err := s.database.Collection("file_grants").Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var out []*model.FileGrant
	for cursor.Next(ctx) {
		var doc fileGrantDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, grantFromDoc(doc))
	}
	return out, cursor.Err()
}

func (s *MongoDBStore) ListFileGrantsByOwnerFile(owner, fileID string) ([]*model.FileGrant, error) {
	return s.listFileGrants(bson.M{"owner_user_id": owner, "file_id": fileID, "revoked_at": bson.M{"$exists": false}})
}

func (s *MongoDBStore) ListFileGrantsByGrantee(grantee string) ([]*model.FileGrant, error) {
	return s.listFileGrants(bson.M{"grantee_user_id": grantee, "revoked_at": bson.M{"$exists": false}})
}

func (s *MongoDBStore) RevokeFileGrant(grantID, owner string) error {
	ctx, cancel := s.opCtx()
	defer cancel()
	_, err := s.database.Collection("file_grants").UpdateOne(ctx, bson.M{"_id": grantID, "owner_user_id": owner, "revoked_at": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"revoked_at": time.Now().UTC()}})
	return err
}

func (s *MongoDBStore) RevokeFileGrantsForFile(owner, fileID string) error {
	ctx, cancel := s.opCtx()
	defer cancel()
	_, err := s.database.Collection("file_grants").UpdateMany(ctx, bson.M{"owner_user_id": owner, "file_id": fileID, "revoked_at": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"revoked_at": time.Now().UTC()}})
	return err
}

func (s *MongoDBStore) RevokeTicketFileGrants(owner, fileID, ticketID string) error {
	ctx, cancel := s.opCtx()
	defer cancel()
	_, err := s.database.Collection("file_grants").UpdateMany(ctx, bson.M{"owner_user_id": owner, "file_id": fileID, "ticket_id": ticketID, "source": model.FileGrantSourceTicket, "revoked_at": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"revoked_at": time.Now().UTC()}})
	return err
}
