package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ghiac/agentize/debuger"
	"github.com/ghiac/agentize/log"
	"github.com/ghiac/agentize/model"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoDBStore is a MongoDB implementation of SessionStore and DebugStore
// It stores sessions, users, messages, tool calls, etc. in MongoDB collections with BSON serialization (backward compatible with JSON)
type MongoDBStore struct {
	client     *mongo.Client
	database   *mongo.Database
	collection *mongo.Collection // sessions collection
	uri        string            // connection URI (retained for diagnostics/dashboard)
	mu         sync.RWMutex

	// Additional collections for DebugStore
	usersCollection             *mongo.Collection
	messagesCollection          *mongo.Collection
	toolCallsCollection         *mongo.Collection
	openedFilesCollection       *mongo.Collection
	userFilesCollection         *mongo.Collection
	summarizationLogsCollection *mongo.Collection
	routeTracesCollection       *mongo.Collection
	reviewsCollection           *mongo.Collection
	taskSchedulesCollection     *mongo.Collection
	taskScheduleRunsCollection  *mongo.Collection
	workflowRunsCollection      *mongo.Collection
	conversationsCollection     *mongo.Collection

	// UserNodes tracks visited nodes for each user (user-level, not session-level)
	userNodes sync.Map
	// userLock maps userID → *sync.Mutex; entries are created with LoadOrStore
	// and never deleted, so a lock can never vanish between lookup and use.
	userLock sync.Map

	opTimeout time.Duration
	quotas    Quotas

	// admission is process-local FIFO state. Durable admission lives on PostgreSQL and SQLite.
	admission *admissionMem
}

// MongoDBStoreConfig holds configuration for MongoDBStore
type MongoDBStoreConfig struct {
	URI        string // MongoDB connection URI (e.g., "mongodb://localhost:27017")
	Database   string // Database name (default: "agentize")
	Collection string // Collection name (default: "sessions")
	// ConnectTimeout bounds the initial connect+ping (default: 10s).
	ConnectTimeout time.Duration
	// OpTimeout bounds each store operation (default: 12s). Bulk deletes use
	// 3× this value.
	OpTimeout time.Duration
}

// DefaultMongoDBStoreConfig returns default configuration
func DefaultMongoDBStoreConfig() MongoDBStoreConfig {
	return MongoDBStoreConfig{
		URI:            "mongodb://localhost:27017",
		Database:       "agentize",
		Collection:     "sessions",
		ConnectTimeout: 10 * time.Second,
		OpTimeout:      12 * time.Second,
	}
}

// opCtx returns a context bounding one store operation by the configured
// operation timeout.
func (s *MongoDBStore) opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.opTimeout)
}

// SetQuotas configures storage quotas (zero values = unlimited). See Quotas.
func (s *MongoDBStore) SetQuotas(q Quotas) { s.quotas = q }

// URI returns the MongoDB connection URI this store was created with. Used by
// the debug dashboard to report the connection target (credentials should be
// redacted before display).
func (s *MongoDBStore) URI() string {
	return s.uri
}

// DatabaseName returns the MongoDB database name in use. Used by the debug
// dashboard to report where data is persisted.
func (s *MongoDBStore) DatabaseName() string {
	if s.database != nil {
		return s.database.Name()
	}
	return ""
}

// BackendInfo describes this backend for diagnostics and the debug dashboard.
// The connection URI is credential-redacted before display.
func (s *MongoDBStore) BackendInfo() debuger.BackendInfo {
	loc := redactURI(s.uri)
	if db := s.DatabaseName(); db != "" {
		loc = loc + "  (db: " + db + ")"
	}
	return debuger.BackendInfo{Type: "MongoDB", Location: loc}
}

// NewMongoDBStore creates a new MongoDB session store
func NewMongoDBStore(config MongoDBStoreConfig) (*MongoDBStore, error) {
	if config.URI == "" {
		config.URI = "mongodb://localhost:27017"
	}
	if config.Database == "" {
		config.Database = "agentize"
	}
	if config.Collection == "" {
		config.Collection = "sessions"
	}
	if config.ConnectTimeout <= 0 {
		config.ConnectTimeout = 10 * time.Second
	}
	if config.OpTimeout <= 0 {
		config.OpTimeout = 12 * time.Second
	}

	ctx, cancel := context.WithTimeout(context.Background(), config.ConnectTimeout)
	defer cancel()

	// Configure connection pool for high load
	clientOptions := options.Client().
		ApplyURI(config.URI).
		SetMaxPoolSize(100).                       // Maximum concurrent connections
		SetMinPoolSize(10).                        // Minimum connections to keep open
		SetMaxConnIdleTime(30 * time.Minute).      // Close idle connections after 30 minutes
		SetRetryWrites(true).                      // Retry write operations on transient errors
		SetRetryReads(true).                       // Retry read operations on transient errors
		SetServerSelectionTimeout(5 * time.Second) // Timeout for server selection

	client, err := mongo.Connect(ctx, clientOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to MongoDB: %w", err)
	}

	// Ping to verify connection
	if err := client.Ping(ctx, nil); err != nil {
		return nil, fmt.Errorf("failed to ping MongoDB: %w", err)
	}

	database := client.Database(config.Database)
	collection := database.Collection(config.Collection)

	store := &MongoDBStore{
		client:                      client,
		database:                    database,
		collection:                  collection,
		uri:                         config.URI,
		usersCollection:             database.Collection("users"),
		messagesCollection:          database.Collection("messages"),
		toolCallsCollection:         database.Collection("tool_calls"),
		openedFilesCollection:       database.Collection("opened_files"),
		userFilesCollection:         database.Collection("user_files"),
		summarizationLogsCollection: database.Collection("summarization_logs"),
		routeTracesCollection:       database.Collection("route_traces"),
		reviewsCollection:           database.Collection("reviews"),
		taskSchedulesCollection:     database.Collection("task_schedules"),
		taskScheduleRunsCollection:  database.Collection("task_schedule_runs"),
		workflowRunsCollection:      database.Collection("workflow_runs"),
		conversationsCollection:     database.Collection("conversations"),
		opTimeout:                   config.OpTimeout,
	}

	// Create indexes
	if err := store.initIndexes(ctx); err != nil {
		client.Disconnect(ctx)
		return nil, fmt.Errorf("failed to create indexes: %w", err)
	}

	return store, nil
}

// unmarshalJSONOrBSON tries to unmarshal JSON first, falls back to BSON for backward compatibility
// This handles the case where old data was stored as BSON but new code expects JSON
func unmarshalJSONOrBSON(data string, v interface{}) error {
	// Try JSON first (new format)
	if err := json.Unmarshal([]byte(data), v); err == nil {
		return nil
	}
	// Fallback to BSON for old data
	return bson.Unmarshal([]byte(data), v)
}

// initIndexes creates the necessary indexes
func (s *MongoDBStore) initIndexes(ctx context.Context) error {
	// Index on user_id
	_, err := s.collection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "user_id", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("failed to create user_id index: %w", err)
	}

	// Index on updated_at
	_, err = s.collection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "updated_at", Value: -1}},
	})
	if err != nil {
		return fmt.Errorf("failed to create updated_at index: %w", err)
	}

	// Unique index for Core sessions (one Core session per user)
	_, err = s.collection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "agent_type", Value: 1},
		},
		Options: options.Index().SetUnique(true).SetPartialFilterExpression(bson.M{
			"agent_type": "core",
		}),
	})
	if err != nil {
		return fmt.Errorf("failed to create unique core session index: %w", err)
	}

	// Compound index for GetNextSessionSeq: user_id + agent_type + session_seq
	// This optimizes the aggregation pipeline that finds MAX(session_seq)
	_, err = s.collection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "agent_type", Value: 1},
			{Key: "session_seq", Value: -1}, // Descending for MAX queries
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create user_agent_seq index: %w", err)
	}

	// ============================================================================
	// Messages Collection Indexes
	// ============================================================================

	// Index for getMaxSeqIDForSession and other session_id queries: session_id
	// This is a simple index for efficient filtering by session_id
	_, err = s.messagesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "session_id", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("failed to create messages session_id index: %w", err)
	}

	// Index for efficient MAX(seq_id) queries: session_id + seq_id
	// This compound index optimizes aggregation pipeline in getMaxSeqIDForSession
	_, err = s.messagesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "session_id", Value: 1},
			{Key: "seq_id", Value: -1}, // Descending for MAX queries
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create messages session_id+seq_id index: %w", err)
	}

	// Index for GetMessagesBySession: session_id + created_at DESC
	_, err = s.messagesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "session_id", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create messages session_id+created_at index: %w", err)
	}

	// Index for GetMessagesByUser: user_id + created_at DESC
	_, err = s.messagesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create messages user_id+created_at index: %w", err)
	}

	// ============================================================================
	// ToolCalls Collection Indexes
	// ============================================================================

	// Index for GetToolCallsBySession: session_id + created_at (query sorts created_at DESC)
	_, err = s.toolCallsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "session_id", Value: 1},
			{Key: "created_at", Value: 1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create tool_calls session_id+created_at index: %w", err)
	}

	// Unique index for GetToolCallByToolID: tool_id (prevents duplicates)
	// Use partial filter to only index non-null tool_id values (for backward compatibility with old data)
	// This allows documents with null/missing tool_id to coexist without violating unique constraint
	_, err = s.toolCallsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tool_id", Value: 1}},
		Options: options.Index().
			SetUnique(true).
			SetPartialFilterExpression(bson.M{"tool_id": bson.M{"$exists": true, "$type": "string"}}),
	})
	if err != nil {
		// If unique index creation fails due to duplicates, fall back to non-unique index
		// This allows the system to work even with duplicate tool_ids
		_, fallbackErr := s.toolCallsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: "tool_id", Value: 1}},
			Options: options.Index().SetPartialFilterExpression(bson.M{"tool_id": bson.M{"$exists": true, "$type": "string"}}),
		})
		if fallbackErr != nil {
			return fmt.Errorf("failed to create tool_calls tool_id index (unique failed: %v, fallback failed: %w)", err, fallbackErr)
		}
		// Non-unique index created successfully - this is acceptable
	}

	// Index for GetToolCallByID: lookup by tool_call_id (OpenAI's ID), not _id
	_, err = s.toolCallsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tool_call_id", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("failed to create tool_calls tool_call_id index: %w", err)
	}

	// ============================================================================
	// OpenedFiles Collection Indexes
	// ============================================================================

	// Index for GetOpenedFilesBySession: session_id
	_, err = s.openedFilesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "session_id", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("failed to create opened_files session_id index: %w", err)
	}

	// Compound index for GetCurrentlyOpenedFilesBySession: session_id + closed_at
	// This supports queries with $exists on closed_at
	_, err = s.openedFilesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "session_id", Value: 1},
			{Key: "closed_at", Value: 1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create opened_files session_id+closed_at index: %w", err)
	}

	// ============================================================================
	// UserFiles Collection Indexes
	// ============================================================================

	// Index for GetUserFilesByUser: user_id + created_at (newest first)
	_, err = s.userFilesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create user_files user_id index: %w", err)
	}

	// Index for GetUserFilesBySession: session_id
	_, err = s.userFilesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "session_id", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("failed to create user_files session_id index: %w", err)
	}

	// ============================================================================
	// SummarizationLogs Collection Indexes
	// ============================================================================

	// Index for GetSummarizationLogsBySession: session_id + created_at ASC
	_, err = s.summarizationLogsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "session_id", Value: 1},
			{Key: "created_at", Value: 1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create summarization_logs session_id+created_at index: %w", err)
	}

	// ============================================================================
	// RouteTraces Collection Indexes
	// ============================================================================

	// Index for GetRouteTracesBySession: session_id + created_at DESC (newest first)
	_, err = s.routeTracesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "session_id", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create route_traces session_id+created_at index: %w", err)
	}

	// Index for GetRouteTracesByUser: user_id + created_at DESC (newest first)
	_, err = s.routeTracesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create route_traces user_id+created_at index: %w", err)
	}

	// ============================================================================
	// Reviews Collection Indexes
	// ============================================================================

	// Index for ListPendingReviews: user_id + status + created_at DESC (newest first)
	_, err = s.reviewsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "status", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create reviews user_id+status index: %w", err)
	}

	// Index for ListPendingReviews across all users: status + created_at DESC.
	_, err = s.reviewsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "status", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create reviews status+created_at index: %w", err)
	}

	// Task scheduler: worker due scan and user-facing list.
	_, err = s.taskSchedulesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "status", Value: 1},
			{Key: "next_run_at", Value: 1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create task_schedules status+next_run_at index: %w", err)
	}
	_, err = s.taskSchedulesCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create task_schedules user_id+created_at index: %w", err)
	}
	_, err = s.taskScheduleRunsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "schedule_id", Value: 1},
			{Key: "started_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create task_schedule_runs schedule_id+started_at index: %w", err)
	}

	// Durable Core workflow list and operational scans.
	_, err = s.workflowRunsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create workflow_runs user_id+created_at index: %w", err)
	}
	_, err = s.workflowRunsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "session_id", Value: 1},
			{Key: "created_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create workflow_runs session_id+created_at index: %w", err)
	}
	_, err = s.workflowRunsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "status", Value: 1},
			{Key: "updated_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create workflow_runs status+updated_at index: %w", err)
	}

	_, err = s.conversationsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "user_id", Value: 1},
			{Key: "updated_at", Value: -1},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create conversations user+updated_at index: %w", err)
	}
	_, err = s.conversationsCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "session_id", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		return fmt.Errorf("failed to create conversations session_id unique index: %w", err)
	}

	return nil
}

// Close closes the MongoDB connection
func (s *MongoDBStore) Close() error {
	ctx, cancel := s.opCtx()
	defer cancel()
	return s.client.Disconnect(ctx)
}

// getOrCreateLock returns the per-user mutex, creating it atomically on first
// use. Entries are never deleted, so the returned lock is always valid.
func (s *MongoDBStore) getOrCreateLock(userID string) *sync.Mutex {
	v, _ := s.userLock.LoadOrStore(userID, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// sessionDocument represents a session document in MongoDB
type sessionDocument struct {
	SessionID  string    `bson:"_id"`
	UserID     string    `bson:"user_id"`
	AgentType  string    `bson:"agent_type"`
	SessionSeq int       `bson:"session_seq"`
	Data       string    `bson:"data"` // JSON serialized Session
	CreatedAt  time.Time `bson:"created_at"`
	UpdatedAt  time.Time `bson:"updated_at"`
}

// extractSessionSeqFromID extracts the sequence number from a session ID
// Format: userID-agentType-s0001 -> 1
// Returns 0 if the format is not recognized
func extractSessionSeqFromID(sessionID string) int {
	return model.SeqFromID(sessionID)
}

// Get retrieves a session by ID
func (s *MongoDBStore) Get(sessionID string) (*model.Session, error) {
	// MongoDB is thread-safe, no mutex needed
	ctx, cancel := s.opCtx()
	defer cancel()

	var doc sessionDocument
	if err := s.errIfAmbiguous(ctx, s.collection, "_id", "sessions", sessionID); err != nil {
		return nil, err
	}
	err := s.collection.FindOne(ctx, bson.M{"_id": sessionID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query session: %w", err)
	}

	session := &model.Session{}
	if err := unmarshalJSONOrBSON(doc.Data, session); err != nil {
		return nil, fmt.Errorf("failed to unmarshal session: %w", err)
	}

	// Restore timestamps
	session.CreatedAt = doc.CreatedAt
	session.UpdatedAt = doc.UpdatedAt

	// Restore MessageSeq from database to ensure it's correct
	// Use MAX(seq_id) from messages collection to get the highest sequence number
	maxSeqID := s.getMaxSeqIDForSession(ctx, sessionID)
	if maxSeqID > session.MessageSeq {
		// Ensure MessageSeq is at least as high as the highest seq_id in the database
		session.MessageSeq = maxSeqID
	}

	// Restore ToolSeq from tool_calls so we never reuse a tool ID (ensures new tool calls are stored with unique IDs)
	maxToolSeq := s.getMaxToolSeqForSession(ctx, sessionID)
	if maxToolSeq > session.ToolSeq {
		log.Log.Debugf("[MongoDBStore] Get | Restoring ToolSeq | SessionID: %s | OldToolSeq: %d | MaxToolSeq: %d", sessionID, session.ToolSeq, maxToolSeq)
		session.ToolSeq = maxToolSeq
	}
	log.Log.Debugf("[MongoDBStore] Get | Final ToolSeq | SessionID: %s | ToolSeq: %d", sessionID, session.ToolSeq)

	return session, nil
}

// getMaxSeqIDForSession returns the maximum seq_id for a session.
// Used to restore MessageSeq counter correctly from database.
// A sort+limit(1) FindOne rides the (session_id, seq_id DESC) index directly —
// no aggregation pipeline needed.
func (s *MongoDBStore) getMaxSeqIDForSession(ctx context.Context, sessionID string) int {
	var result struct {
		SeqID int `bson:"seq_id"`
	}
	err := s.messagesCollection.FindOne(ctx,
		bson.M{"session_id": sessionID},
		options.FindOne().
			SetSort(bson.D{{Key: "seq_id", Value: -1}}).
			SetProjection(bson.M{"seq_id": 1}),
	).Decode(&result)
	if err == mongo.ErrNoDocuments {
		return 0
	}
	if err != nil {
		// Fallback: old data without a seq_id field — scan and unmarshal.
		return s.getMaxSeqIDForSessionFallback(ctx, sessionID)
	}
	if result.SeqID == 0 {
		// Documents may predate the denormalized seq_id field.
		return s.getMaxSeqIDForSessionFallback(ctx, sessionID)
	}
	return result.SeqID
}

// getMaxToolSeqForSession returns the maximum tool sequence number for a session from tool_calls collection.
func (s *MongoDBStore) getMaxToolSeqForSession(ctx context.Context, sessionID string) int {
	cursor, err := s.toolCallsCollection.Find(ctx, bson.M{"session_id": sessionID}, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		log.Log.Warnf("[MongoDBStore] getMaxToolSeqForSession query error | SessionID: %s | Error: %v", sessionID, err)
		return 0
	}
	defer cursor.Close(ctx)
	maxSeq := 0
	count := 0
	for cursor.Next(ctx) {
		var doc struct {
			ID string `bson:"_id"`
		}
		if err := cursor.Decode(&doc); err != nil {
			continue
		}
		count++
		if seq := parseToolSeqFromToolID(doc.ID); seq > maxSeq {
			maxSeq = seq
		}
	}
	log.Log.Debugf("[MongoDBStore] getMaxToolSeqForSession | SessionID: %s | Found: %d tool_calls | MaxSeq: %d", sessionID, count, maxSeq)
	return maxSeq
}

// getMaxSeqIDForSessionFallback is a fallback method for old data without seq_id field.
// Reads all messages and unmarshals JSON to find max SeqID.
func (s *MongoDBStore) getMaxSeqIDForSessionFallback(ctx context.Context, sessionID string) int {
	cursor, err := s.messagesCollection.Find(ctx, bson.M{"session_id": sessionID})
	if err != nil {
		return 0
	}
	defer cursor.Close(ctx)

	maxSeqID := 0
	for cursor.Next(ctx) {
		var doc messageDocument
		if err := cursor.Decode(&doc); err != nil {
			continue
		}

		// If seq_id is already in document (new format), use it directly
		if doc.SeqID > maxSeqID {
			maxSeqID = doc.SeqID
			continue
		}

		// Fallback: unmarshal JSON to get SeqID (for old data)
		message := &model.Message{}
		if err := unmarshalJSONOrBSON(doc.Data, message); err != nil {
			continue
		}

		if message.SeqID > maxSeqID {
			maxSeqID = message.SeqID
		}
	}

	return maxSeqID
}

// Put stores or updates a session
// For Core sessions, this ensures only one Core session exists per user
func (s *MongoDBStore) Put(session *model.Session) error {
	fillSessionIDs(session)
	if err := validateSession(session); err != nil {
		return err
	}

	// Ensure user exists when storing a session (otherwise user is never created on first session)
	if _, err := s.GetOrCreateUser(session.UserID); err != nil {
		return fmt.Errorf("ensure user for session: %w", err)
	}

	// For Core sessions, use PutCoreSession to ensure uniqueness
	if session.AgentType == model.AgentTypeCore {
		return s.PutCoreSession(session)
	}

	// MongoDB is thread-safe, no mutex needed
	session.UpdatedAt = time.Now()

	data, err := json.Marshal(session)
	if err != nil {
		return fmt.Errorf("failed to marshal session: %w", err)
	}

	docID := scopedMongoID(session.UserID, session.SessionID)
	doc := sessionDocument{
		SessionID:  docID,
		UserID:     session.UserID,
		AgentType:  string(session.AgentType),
		SessionSeq: sessionSeqValue(session),
		Data:       string(data),
		CreatedAt:  session.CreatedAt,
		UpdatedAt:  session.UpdatedAt,
	}

	ctx, cancel := s.opCtx()
	defer cancel()

	opts := options.Replace().SetUpsert(true)
	_, err = s.collection.ReplaceOne(ctx, bson.M{"_id": docID}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to store session: %w", err)
	}

	return nil
}

// Delete removes a session
func (s *MongoDBStore) Delete(sessionID string) error {
	ctx, cancel := s.opCtx()
	defer cancel()

	if err := s.errIfAmbiguous(ctx, s.collection, "_id", "sessions", sessionID); err != nil {
		return err
	}
	_, err := s.collection.DeleteOne(ctx, bson.M{"_id": sessionID})
	if err != nil {
		return fmt.Errorf("failed to delete session: %w", err)
	}
	auditDeletion("session", sessionID, "")
	return nil
}

func (s *MongoDBStore) DeleteUserSession(userID, sessionID string) error {
	ctx, cancel := s.opCtx()
	defer cancel()

	res, err := s.collection.DeleteOne(ctx, bson.M{"user_id": userID, "_id": scopedMongoID(userID, sessionID)})
	if err != nil {
		return fmt.Errorf("failed to delete session: %w", err)
	}
	if res.DeletedCount == 0 {
		_, err = s.collection.DeleteOne(ctx, bson.M{"user_id": userID, "_id": sessionID})
		if err != nil {
			return fmt.Errorf("failed to delete session: %w", err)
		}
	}
	auditDeletion("session", sessionID, userID)
	return nil
}

// DeleteUserData deletes all Agentize data for a user (sessions, conversations,
// messages, tool calls, summarization logs, files, traces, workflows, schedules,
// reviews) and resets the kept user row: session pointers, ID counters, and
// cross-conversation context. Unbans the user.
func (s *MongoDBStore) DeleteUserData(userID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	userFilter := bson.M{"user_id": userID}

	// Get session IDs for this user (needed for collections that use session_id)
	sessions, err := s.List(userID)
	if err != nil {
		return fmt.Errorf("failed to list sessions: %w", err)
	}
	sessionIDs := make([]string, 0, len(sessions))
	for _, sess := range sessions {
		sessionIDs = append(sessionIDs, sess.SessionID)
	}

	// Delete messages by user_id
	if _, err := s.messagesCollection.DeleteMany(ctx, userFilter); err != nil {
		return fmt.Errorf("failed to delete messages: %w", err)
	}

	for _, name := range []string{"file_operations", "file_counters"} {
		if _, err := s.database.Collection(name).DeleteMany(ctx, userFilter); err != nil {
			return err
		}
	}
	if _, err := s.database.Collection("file_grants").DeleteMany(ctx, bson.M{"$or": []bson.M{{"owner_user_id": userID}, {"grantee_user_id": userID}}}); err != nil {
		return err
	}
	// Delete user_files by user_id
	if _, err := s.userFilesCollection.DeleteMany(ctx, userFilter); err != nil {
		return fmt.Errorf("failed to delete user_files: %w", err)
	}

	// Delete route_traces by user_id
	if _, err := s.routeTracesCollection.DeleteMany(ctx, userFilter); err != nil {
		return fmt.Errorf("failed to delete route_traces: %w", err)
	}

	// Delete durable workflows by user_id.
	if _, err := s.workflowRunsCollection.DeleteMany(ctx, userFilter); err != nil {
		return fmt.Errorf("failed to delete workflow_runs: %w", err)
	}

	// Delete reviews by user_id
	if _, err := s.reviewsCollection.DeleteMany(ctx, userFilter); err != nil {
		return fmt.Errorf("failed to delete reviews: %w", err)
	}

	// Delete schedules and their history. Run documents are keyed by schedule,
	// so collect the owner's schedule ids before removing the parent rows.
	scheduleIDs, err := s.taskSchedulesCollection.Distinct(ctx, "schedule_id", userFilter)
	if err != nil {
		return fmt.Errorf("failed to list task_schedules: %w", err)
	}
	runFilter := bson.M{"user_id": userID}
	if len(scheduleIDs) > 0 {
		runFilter = bson.M{"$or": []bson.M{
			{"user_id": userID},
			{"schedule_id": bson.M{"$in": scheduleIDs}, "user_id": bson.M{"$in": bson.A{"", nil}}},
			{"schedule_id": bson.M{"$in": scheduleIDs}, "user_id": bson.M{"$exists": false}},
		}}
	}
	if _, err := s.taskScheduleRunsCollection.DeleteMany(ctx, runFilter); err != nil {
		return fmt.Errorf("failed to delete task_schedule_runs: %w", err)
	}
	if _, err := s.taskSchedulesCollection.DeleteMany(ctx, userFilter); err != nil {
		return fmt.Errorf("failed to delete task_schedules: %w", err)
	}

	// Delete tool_calls, summarization_logs and opened_files. These now carry a
	// top-level user_id (like SQLite), so delete by user_id — which, unlike the
	// previous session-id-in-list approach, also catches children of a session
	// created concurrently during the delete (the S6 race). The session_id
	// branch is kept so documents written before this field existed are still
	// cleaned up; the $or is a strict superset of the old filter, so it can never
	// delete less than before.
	childFilter := bson.M{"user_id": userID}
	if len(sessionIDs) > 0 {
		childFilter = bson.M{"$or": []bson.M{
			{"user_id": userID},
			{"session_id": bson.M{"$in": sessionIDs}, "user_id": bson.M{"$in": bson.A{"", nil}}},
			{"session_id": bson.M{"$in": sessionIDs}, "user_id": bson.M{"$exists": false}},
		}}
	}
	if _, err := s.toolCallsCollection.DeleteMany(ctx, childFilter); err != nil {
		return fmt.Errorf("failed to delete tool_calls: %w", err)
	}
	if _, err := s.summarizationLogsCollection.DeleteMany(ctx, childFilter); err != nil {
		return fmt.Errorf("failed to delete summarization_logs: %w", err)
	}
	if _, err := s.openedFilesCollection.DeleteMany(ctx, childFilter); err != nil {
		return fmt.Errorf("failed to delete opened_files: %w", err)
	}

	if _, err := s.conversationsCollection.DeleteMany(ctx, userFilter); err != nil {
		return fmt.Errorf("failed to delete conversations: %w", err)
	}

	// Delete sessions
	if _, err := s.collection.DeleteMany(ctx, userFilter); err != nil {
		return fmt.Errorf("failed to delete sessions: %w", err)
	}

	// Keep the user row (identity) but wipe runtime + durable memory.
	var doc userDocument
	err = s.usersCollection.FindOne(ctx, bson.M{"_id": userID}).Decode(&doc)
	if err == nil {
		user := &model.User{}
		if json.Unmarshal([]byte(doc.Data), user) == nil {
			user.ResetAfterDataDelete()
			if userData, err := json.Marshal(user); err == nil {
				opts := options.Replace().SetUpsert(true)
				doc.Data = string(userData)
				doc.UpdatedAt = user.UpdatedAt
				_, _ = s.usersCollection.ReplaceOne(ctx, bson.M{"_id": userID}, doc, opts)
			}
		}
	}

	s.userNodes.Delete(userID)
	auditDeletion("user_data", userID, userID)
	return nil
}

// List returns all sessions for a user
func (s *MongoDBStore) List(userID string) ([]*model.Session, error) {
	// MongoDB is thread-safe, no mutex needed
	ctx, cancel := s.opCtx()
	defer cancel()

	cursor, err := s.collection.Find(ctx, bson.M{"user_id": userID}, options.Find().SetSort(bson.D{{Key: "updated_at", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query sessions: %w", err)
	}
	defer cursor.Close(ctx)

	var sessions []*model.Session
	for cursor.Next(ctx) {
		var doc sessionDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode session: %w", err)
		}

		session := &model.Session{}
		if err := unmarshalJSONOrBSON(doc.Data, session); err != nil {
			return nil, fmt.Errorf("failed to unmarshal session: %w", err)
		}

		// Restore timestamps
		session.CreatedAt = doc.CreatedAt
		session.UpdatedAt = doc.UpdatedAt

		sessions = append(sessions, session)
	}

	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating sessions: %w", err)
	}

	return sessions, nil
}

// GetNextSessionSeq returns the next session sequence number for a user and agent type
// Uses MAX(session_seq) to avoid duplicate IDs when sessions are deleted
func (s *MongoDBStore) GetNextSessionSeq(userID string, agentType model.AgentType) (int, error) {
	_ = agentType
	ctx, cancel := s.opCtx()
	defer cancel()

	pipeline := mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"user_id": userID}}},
		{{Key: "$group", Value: bson.M{
			"_id":     nil,
			"max_seq": bson.M{"$max": "$session_seq"},
		}}},
	}

	cursor, err := s.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return 0, fmt.Errorf("failed to aggregate sessions: %w", err)
	}
	defer cursor.Close(ctx)

	var result struct {
		MaxSeq *int `bson:"max_seq"`
	}

	if cursor.Next(ctx) {
		if err := cursor.Decode(&result); err != nil {
			return 0, fmt.Errorf("failed to decode result: %w", err)
		}
		if result.MaxSeq != nil {
			return *result.MaxSeq + 1, nil
		}
	}

	return 1, nil
}

// GetCoreSession returns the Core session for a user
// For each user, there should be only one Core session
// If no Core session exists, it returns nil without error
func (s *MongoDBStore) GetCoreSession(userID string) (*model.Session, error) {
	// MongoDB is thread-safe, no mutex needed
	ctx, cancel := s.opCtx()
	defer cancel()

	var doc sessionDocument
	err := s.collection.FindOne(ctx, bson.M{
		"user_id":    userID,
		"agent_type": string(model.AgentTypeCore),
	}).Decode(&doc)

	if err == mongo.ErrNoDocuments {
		return nil, nil // No Core session found, return nil without error
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query core session: %w", err)
	}

	session := &model.Session{}
	if err := unmarshalJSONOrBSON(doc.Data, session); err != nil {
		return nil, fmt.Errorf("failed to unmarshal session: %w", err)
	}

	// Restore timestamps
	session.CreatedAt = doc.CreatedAt
	session.UpdatedAt = doc.UpdatedAt

	// Restore seq counters from persisted rows so core-session ID generation never
	// reuses an ID. Mirrors Get() and the SQLite backend for cross-store parity.
	if maxSeqID := s.getMaxSeqIDForSession(ctx, session.SessionID); maxSeqID > session.MessageSeq {
		session.MessageSeq = maxSeqID
	}
	if maxToolSeq := s.getMaxToolSeqForSession(ctx, session.SessionID); maxToolSeq > session.ToolSeq {
		session.ToolSeq = maxToolSeq
	}

	return session, nil
}

// PutCoreSession stores or updates a Core session for a user
// This ensures only one Core session exists per user by deleting any existing Core sessions first
func (s *MongoDBStore) PutCoreSession(session *model.Session) error {
	if err := validateSession(session); err != nil {
		return err
	}
	if session.AgentType != model.AgentTypeCore {
		return fmt.Errorf("session must be of type Core")
	}

	// Ensure user exists when storing a session
	if _, err := s.GetOrCreateUser(session.UserID); err != nil {
		return fmt.Errorf("ensure user for core session: %w", err)
	}

	// MongoDB is thread-safe, no mutex needed
	ctx, cancel := s.opCtx()
	defer cancel()

	// Delete any existing Core sessions for this user
	_, err := s.collection.DeleteMany(ctx, bson.M{
		"user_id":    session.UserID,
		"agent_type": string(model.AgentTypeCore),
	})
	if err != nil {
		return fmt.Errorf("failed to delete existing core sessions: %w", err)
	}

	// Now store the new Core session
	session.UpdatedAt = time.Now()

	data, err := json.Marshal(session)
	if err != nil {
		return fmt.Errorf("failed to marshal session: %w", err)
	}

	docID := scopedMongoID(session.UserID, session.SessionID)
	doc := sessionDocument{
		SessionID:  docID,
		UserID:     session.UserID,
		AgentType:  string(session.AgentType),
		SessionSeq: sessionSeqValue(session),
		Data:       string(data),
		CreatedAt:  session.CreatedAt,
		UpdatedAt:  session.UpdatedAt,
	}

	// Upsert by scoped _id so two users may both own session "1".
	opts := options.Replace().SetUpsert(true)
	_, err = s.collection.ReplaceOne(ctx, bson.M{"_id": docID}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to store core session: %w", err)
	}

	return nil
}

// AddVisitedNode adds a visited node for a user
// This tracks nodes at user level, across all sessions
func (s *MongoDBStore) AddVisitedNode(userID string, nodeDigest *model.NodeDigest) {
	if nodeDigest == nil {
		return
	}

	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	if userNodes, ok := s.userNodes.Load(userID); ok {
		un := userNodes.(*UserNodes)
		if un.VisitedNodes == nil {
			un.VisitedNodes = make(map[string]*model.NodeDigest)
		}
		un.VisitedNodes[nodeDigest.Path] = nodeDigest
		un.LastActivity = time.Now()
		s.userNodes.Store(userID, un)
	} else {
		un := &UserNodes{
			VisitedNodes: map[string]*model.NodeDigest{
				nodeDigest.Path: nodeDigest,
			},
			LastActivity: time.Now(),
		}
		s.userNodes.Store(userID, un)
	}
}

// GetVisitedNodes returns all visited nodes for a user
func (s *MongoDBStore) GetVisitedNodes(userID string) map[string]*model.NodeDigest {
	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	if userNodes, ok := s.userNodes.Load(userID); ok {
		un := userNodes.(*UserNodes)
		// Return a copy to prevent external modification
		result := make(map[string]*model.NodeDigest)
		for k, v := range un.VisitedNodes {
			// Create a copy of NodeDigest
			digestCopy := *v
			result[k] = &digestCopy
		}
		return result
	}
	return make(map[string]*model.NodeDigest)
}

// GetVisitedNodePaths returns a list of visited node paths for a user
func (s *MongoDBStore) GetVisitedNodePaths(userID string) []string {
	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	if userNodes, ok := s.userNodes.Load(userID); ok {
		un := userNodes.(*UserNodes)
		paths := make([]string, 0, len(un.VisitedNodes))
		for path := range un.VisitedNodes {
			paths = append(paths, path)
		}
		return paths
	}
	return []string{}
}

// HasVisitedNode checks if a user has visited a specific node
func (s *MongoDBStore) HasVisitedNode(userID string, nodePath string) bool {
	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	if userNodes, ok := s.userNodes.Load(userID); ok {
		un := userNodes.(*UserNodes)
		_, exists := un.VisitedNodes[nodePath]
		return exists
	}
	return false
}

// ClearVisitedNodes clears all visited nodes for a user
func (s *MongoDBStore) ClearVisitedNodes(userID string) {
	lock := s.getOrCreateLock(userID)
	lock.Lock()
	defer lock.Unlock()

	s.userNodes.Delete(userID)
}

// NewMongoDBStoreFromURI creates a new MongoDB session store from a connection URI
// This is a convenience function that uses default database and collection names
// Example: store, err := NewMongoDBStoreFromURI("mongodb://localhost:27017")
func NewMongoDBStoreFromURI(uri string) (model.SessionStore, error) {
	config := DefaultMongoDBStoreConfig()
	config.URI = uri
	return NewMongoDBStore(config)
}

// ============================================================================
// DebugStore Interface Implementation
// ============================================================================

// GetSession is an alias for Get to match DebugStore interface
func (s *MongoDBStore) GetSession(sessionID string) (*model.Session, error) {
	return s.Get(sessionID)
}

// GetAllSessions returns all sessions grouped by userID
func (s *MongoDBStore) GetAllSessions() (map[string][]*model.Session, error) {
	// MongoDB is thread-safe, no mutex needed
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	cursor, err := s.collection.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "updated_at", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query sessions: %w", err)
	}
	defer cursor.Close(ctx)

	result := make(map[string][]*model.Session)
	for cursor.Next(ctx) {
		var doc sessionDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode session: %w", err)
		}

		session := &model.Session{}
		if err := unmarshalJSONOrBSON(doc.Data, session); err != nil {
			return nil, fmt.Errorf("failed to unmarshal session: %w", err)
		}

		session.CreatedAt = doc.CreatedAt
		session.UpdatedAt = doc.UpdatedAt

		result[doc.UserID] = append(result[doc.UserID], session)
	}

	return result, cursor.Err()
}

// userDocument represents a user document in MongoDB.
// Uses _id for MongoDB primary key and user_id for alignment with SQLite schema (same value).
type userDocument struct {
	UserID    string    `bson:"_id"`     // MongoDB primary key
	UserIDAlt string    `bson:"user_id"` // same as _id; aligns stored shape with SQLite (users.user_id)
	Data      string    `bson:"data"`    // JSON serialized User
	CreatedAt time.Time `bson:"created_at"`
	UpdatedAt time.Time `bson:"updated_at"`
}

// GetUser retrieves a user by ID
func (s *MongoDBStore) GetUser(userID string) (*model.User, error) {
	ctx, cancel := s.opCtx()
	defer cancel()

	var doc userDocument
	err := s.usersCollection.FindOne(ctx, bson.M{"_id": userID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil // User not found
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query user: %w", err)
	}

	user := &model.User{}
	if err := unmarshalJSONOrBSON(doc.Data, user); err != nil {
		return nil, fmt.Errorf("failed to unmarshal user: %w", err)
	}

	// Initialize ActiveSessionIDs if nil (backward compatibility for old users)
	if user.ActiveSessionIDs == nil {
		user.ActiveSessionIDs = make(map[model.AgentType]string)
	}

	// Initialize SessionSeqs if nil (backward compatibility for old users)
	if user.SessionSeqs == nil {
		user.SessionSeqs = make(map[model.AgentType]int)
	}

	return user, nil
}

// PutUser stores or updates a user
func (s *MongoDBStore) PutUser(user *model.User) error {
	if err := validateUser(user); err != nil {
		return err
	}

	ctx, cancel := s.opCtx()
	defer cancel()

	data, err := json.Marshal(user)
	if err != nil {
		return fmt.Errorf("failed to marshal user: %w", err)
	}

	doc := userDocument{
		UserID:    user.UserID,
		UserIDAlt: user.UserID, // align with SQLite: stored as user_id
		Data:      string(data),
		CreatedAt: user.CreatedAt,
		UpdatedAt: time.Now(),
	}

	opts := options.Replace().SetUpsert(true)
	_, err = s.usersCollection.ReplaceOne(ctx, bson.M{"_id": user.UserID}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to store user: %w", err)
	}

	return nil
}

// GetOrCreateUser gets an existing user or creates a new one
func (s *MongoDBStore) GetOrCreateUser(userID string) (*model.User, error) {
	user, err := s.GetUser(userID)
	if err != nil {
		return nil, err
	}
	if user != nil {
		needsSave := false

		// Compute SessionSeqs from existing sessions if empty (backward compatibility)
		if len(user.SessionSeqs) == 0 {
			if err := s.computeSessionSeqs(user); err == nil && len(user.SessionSeqs) > 0 {
				needsSave = true
			}
		}

		// Compute ActiveSessionIDs from existing sessions if empty (backward compatibility)
		if len(user.ActiveSessionIDs) == 0 {
			if err := s.computeActiveSessionIDs(user); err == nil && len(user.ActiveSessionIDs) > 0 {
				needsSave = true
			}
		}

		// Save user if any backward compatibility computation was done. The
		// backfill is logged so a buggy computation can be traced instead of
		// silently poisoning the record.
		if needsSave {
			log.Log.Infof("store: backfilled SessionSeqs/ActiveSessionIDs for user %s (seqs=%v, active=%v)",
				user.UserID, user.SessionSeqs, user.ActiveSessionIDs)
			if err := s.PutUser(user); err != nil {
				log.Log.Warnf("store: failed to persist backfilled user %s: %v", user.UserID, err)
			}
		}

		return user, nil
	}

	// Create new user
	user = model.NewUser(userID)
	if err := s.PutUser(user); err != nil {
		return nil, err
	}
	return user, nil
}

// computeSessionSeqs computes SessionSeqs from existing sessions for backward compatibility
// This is called when a user has no SessionSeqs (old user migrating to new format)
func (s *MongoDBStore) computeSessionSeqs(user *model.User) error {
	if user == nil {
		return nil
	}

	// Get all sessions for this user
	sessions, err := s.List(user.UserID)
	if err != nil {
		return err
	}

	// Count sessions by agent type
	seqCounts := make(map[model.AgentType]int)
	for _, session := range sessions {
		if session.AgentType != "" {
			seqCounts[session.AgentType]++
		}
	}

	// Update user's SessionSeqs
	if user.SessionSeqs == nil {
		user.SessionSeqs = make(map[model.AgentType]int)
	}
	for agentType, count := range seqCounts {
		user.SessionSeqs[agentType] = count
	}

	return nil
}

// computeActiveSessionIDs computes ActiveSessionIDs from existing sessions for backward compatibility
// This is called when a user has no ActiveSessionIDs (old user migrating to new format)
// For each agent type, it selects the most recently updated session as the active session
func (s *MongoDBStore) computeActiveSessionIDs(user *model.User) error {
	if user == nil {
		return nil
	}

	// Get all sessions for this user
	sessions, err := s.List(user.UserID)
	if err != nil {
		return err
	}

	// Find the most recent session for each agent type
	latestByType := make(map[model.AgentType]*model.Session)
	for _, session := range sessions {
		if session.AgentType == "" {
			continue
		}
		existing := latestByType[session.AgentType]
		if existing == nil || session.UpdatedAt.After(existing.UpdatedAt) {
			latestByType[session.AgentType] = session
		}
	}

	// Update user's ActiveSessionIDs
	if user.ActiveSessionIDs == nil {
		user.ActiveSessionIDs = make(map[model.AgentType]string)
	}
	for agentType, session := range latestByType {
		user.ActiveSessionIDs[agentType] = session.SessionID
	}

	return nil
}

// GetAllUsers returns all users
func (s *MongoDBStore) GetAllUsers() ([]*model.User, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	cursor, err := s.usersCollection.Find(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("failed to query users: %w", err)
	}
	defer cursor.Close(ctx)

	var users []*model.User
	for cursor.Next(ctx) {
		var doc userDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode user: %w", err)
		}

		user := &model.User{}
		if err := unmarshalJSONOrBSON(doc.Data, user); err != nil {
			return nil, fmt.Errorf("failed to unmarshal user: %w", err)
		}

		users = append(users, user)
	}

	return users, cursor.Err()
}

// messageDocument represents a message document in MongoDB
type messageDocument struct {
	MessageID string    `bson:"_id"`
	SessionID string    `bson:"session_id"`
	UserID    string    `bson:"user_id"`
	SeqID     int       `bson:"seq_id,omitempty"` // Sequence ID for efficient querying (added for optimization)
	Data      string    `bson:"data"`             // JSON serialized Message
	CreatedAt time.Time `bson:"created_at"`
}

// PutMessage stores a message
func (s *MongoDBStore) PutMessage(message *model.Message) error {
	if err := validateMessage(message); err != nil {
		return err
	}

	ctx, cancel := s.opCtx()
	defer cancel()

	// An upsert of an existing logical message is an edit and must not consume
	// another quota slot (schedule status messages rely on this across runs).
	docID := scopedChildMongoID(message.UserID, message.SessionID, message.MessageID)
	existing, err := s.messagesCollection.CountDocuments(ctx, bson.M{"_id": docID}, options.Count().SetLimit(1))
	if err != nil {
		return fmt.Errorf("failed to check existing message: %w", err)
	}
	if existing == 0 {
		if err := s.checkMessageQuota(ctx, message.UserID, message.SessionID, 1); err != nil {
			return err
		}
	}

	data, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	doc := messageDocument{
		MessageID: docID,
		SessionID: message.SessionID,
		UserID:    message.UserID,
		SeqID:     message.SeqID,
		Data:      string(data),
		CreatedAt: message.CreatedAt,
	}

	opts := options.Replace().SetUpsert(true)
	_, err = s.messagesCollection.ReplaceOne(ctx, bson.M{"_id": docID}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to store message: %w", err)
	}

	return nil
}

// checkMessageQuota enforces MaxMessagesPerSession (when configured) for n new
// messages in sessionID.
func (s *MongoDBStore) checkMessageQuota(ctx context.Context, userID, sessionID string, n int) error {
	if s.quotas.MaxMessagesPerSession <= 0 {
		return nil
	}
	filter := bson.M{"session_id": sessionID}
	if strings.TrimSpace(userID) != "" {
		filter["user_id"] = userID
	}
	count, err := s.messagesCollection.CountDocuments(ctx, filter)
	if err != nil {
		return fmt.Errorf("failed to count messages for quota: %w", err)
	}
	if int(count)+n > s.quotas.MaxMessagesPerSession {
		return fmt.Errorf("%w: session %s has %d messages (max %d)",
			ErrQuotaExceeded, sessionID, count, s.quotas.MaxMessagesPerSession)
	}
	return nil
}

// checkUserFileQuota enforces per-user file-count and byte quotas (when
// configured) for a new/updated file record.
func (s *MongoDBStore) checkUserFileQuota(ctx context.Context, f *model.UserFile) error {
	if s.quotas.MaxUserFilesPerUser <= 0 && s.quotas.MaxFileBytesPerUser <= 0 {
		return nil
	}
	files, err := s.GetUserFilesByUser(f.UserID)
	if err != nil {
		return fmt.Errorf("failed to list user files for quota: %w", err)
	}
	count := 0
	var bytes int64
	exists := false
	for _, existing := range files {
		count++
		bytes += existing.Size
		if existing.FileID == f.FileID {
			exists = true
		}
	}
	if s.quotas.MaxUserFilesPerUser > 0 && !exists && count+1 > s.quotas.MaxUserFilesPerUser {
		return fmt.Errorf("%w: user %s has %d files (max %d)",
			ErrQuotaExceeded, f.UserID, count, s.quotas.MaxUserFilesPerUser)
	}
	if s.quotas.MaxFileBytesPerUser > 0 && bytes+f.Size > s.quotas.MaxFileBytesPerUser {
		return fmt.Errorf("%w: user %s would exceed %d bytes of files",
			ErrQuotaExceeded, f.UserID, s.quotas.MaxFileBytesPerUser)
	}
	return nil
}

// PutMessages stores a batch of messages with one bulk write instead of O(N)
// round trips. All messages are validated first; quota checks run per session.
func (s *MongoDBStore) PutMessages(messages []*model.Message) error {
	if len(messages) == 0 {
		return nil
	}
	for _, m := range messages {
		if err := validateMessage(m); err != nil {
			return err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	if s.quotas.MaxMessagesPerSession > 0 {
		type quotaKey struct{ userID, sessionID string }
		perSession := make(map[quotaKey]int)
		for _, m := range messages {
			perSession[quotaKey{m.UserID, m.SessionID}]++
		}
		for key, n := range perSession {
			if err := s.checkMessageQuota(ctx, key.userID, key.sessionID, n); err != nil {
				return err
			}
		}
	}

	models := make([]mongo.WriteModel, 0, len(messages))
	for _, m := range messages {
		data, err := json.Marshal(m)
		if err != nil {
			return fmt.Errorf("failed to marshal message %s: %w", m.MessageID, err)
		}
		doc := messageDocument{
			MessageID: m.MessageID,
			SessionID: m.SessionID,
			UserID:    m.UserID,
			SeqID:     m.SeqID,
			Data:      string(data),
			CreatedAt: m.CreatedAt,
		}
		models = append(models, mongo.NewReplaceOneModel().
			SetFilter(bson.M{"_id": m.MessageID}).
			SetReplacement(doc).
			SetUpsert(true))
	}
	if _, err := s.messagesCollection.BulkWrite(ctx, models); err != nil {
		return fmt.Errorf("failed to bulk store messages: %w", err)
	}
	return nil
}

// GetMessagesBySessionPage returns one page of a session's messages, newest
// first (same ordering and defaults as the SQLite backend).
func (s *MongoDBStore) GetMessagesBySessionPage(sessionID string, limit, offset int) ([]*model.Message, error) {
	if limit <= 0 {
		limit = messagesPageSize
	}
	if offset < 0 {
		offset = 0
	}
	ctx, cancel := s.opCtx()
	defer cancel()

	cursor, err := s.messagesCollection.Find(ctx, bson.M{"session_id": sessionID},
		options.Find().
			SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "seq_id", Value: -1}}).
			SetSkip(int64(offset)).
			SetLimit(int64(limit)))
	if err != nil {
		return nil, fmt.Errorf("failed to query messages: %w", err)
	}
	defer cursor.Close(ctx)
	return decodeMessageCursor(ctx, cursor)
}

// decodeMessageCursor drains a messages cursor into model.Message values.
func decodeMessageCursor(ctx context.Context, cursor *mongo.Cursor) ([]*model.Message, error) {
	var messages []*model.Message
	for cursor.Next(ctx) {
		var doc messageDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode message: %w", err)
		}

		message := &model.Message{}
		if err := unmarshalJSONOrBSON(doc.Data, message); err != nil {
			return nil, fmt.Errorf("failed to unmarshal message: %w", err)
		}
		message.HydrateUsageMeta()

		messages = append(messages, message)
	}
	return messages, cursor.Err()
}

// GetMessagesBySession returns all messages for a session, newest first. It is
// implemented via pages internally; prefer GetMessagesBySessionPage for
// sessions that can grow without bound.
func (s *MongoDBStore) GetMessagesBySession(sessionID string) ([]*model.Message, error) {
	var all []*model.Message
	for offset := 0; ; offset += messagesPageSize {
		page, err := s.GetMessagesBySessionPage(sessionID, messagesPageSize, offset)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < messagesPageSize {
			return all, nil
		}
	}
}

// GetMessagesByUser returns all messages for a user
func (s *MongoDBStore) GetMessagesByUser(userID string) ([]*model.Message, error) {
	ctx, cancel := s.opCtx()
	defer cancel()

	cursor, err := s.messagesCollection.Find(ctx, bson.M{"user_id": userID}, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query messages: %w", err)
	}
	defer cursor.Close(ctx)

	var messages []*model.Message
	for cursor.Next(ctx) {
		var doc messageDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode message: %w", err)
		}

		message := &model.Message{}
		if err := unmarshalJSONOrBSON(doc.Data, message); err != nil {
			return nil, fmt.Errorf("failed to unmarshal message: %w", err)
		}
		message.HydrateUsageMeta()

		messages = append(messages, message)
	}

	return messages, cursor.Err()
}

// GetAllMessages returns all messages
func (s *MongoDBStore) GetAllMessages() ([]*model.Message, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	cursor, err := s.messagesCollection.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query messages: %w", err)
	}
	defer cursor.Close(ctx)

	var messages []*model.Message
	for cursor.Next(ctx) {
		var doc messageDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode message: %w", err)
		}

		message := &model.Message{}
		if err := unmarshalJSONOrBSON(doc.Data, message); err != nil {
			return nil, fmt.Errorf("failed to unmarshal message: %w", err)
		}
		message.HydrateUsageMeta()

		messages = append(messages, message)
	}

	return messages, cursor.Err()
}

// openedFileDocument represents an opened file document in MongoDB
type openedFileDocument struct {
	ID        string    `bson:"_id"`
	SessionID string    `bson:"session_id"`
	UserID    string    `bson:"user_id"` // aligns with SQLite; lets DeleteUserData/Verify filter by user
	FilePath  string    `bson:"file_path"`
	Data      string    `bson:"data"` // JSON serialized OpenedFile
	OpenedAt  time.Time `bson:"opened_at"`
	ClosedAt  time.Time `bson:"closed_at,omitempty"`
}

// AddOpenedFile records that a file was opened
func (s *MongoDBStore) AddOpenedFile(openedFile *model.OpenedFile) error {
	if err := validateOpenedFile(openedFile); err != nil {
		return err
	}

	ctx, cancel := s.opCtx()
	defer cancel()

	data, err := json.Marshal(openedFile)
	if err != nil {
		return fmt.Errorf("failed to marshal opened file: %w", err)
	}

	id := openedFileMongoID(openedFile.UserID, openedFile.SessionID, openedFile.FilePath)
	doc := openedFileDocument{
		ID:        id,
		SessionID: openedFile.SessionID,
		UserID:    openedFile.UserID,
		FilePath:  openedFile.FilePath,
		Data:      string(data),
		OpenedAt:  openedFile.OpenedAt,
	}

	opts := options.Replace().SetUpsert(true)
	_, err = s.openedFilesCollection.ReplaceOne(ctx, bson.M{"_id": id}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to store opened file: %w", err)
	}

	return nil
}

func openedFileMongoID(userID, sessionID, filePath string) string {
	return scopedMongoID(userID, sessionID) + ":" + filePath
}

func legacyOpenedFileMongoID(sessionID, filePath string) string {
	return sessionID + ":" + filePath
}

// CloseOpenedFile marks the currently-open record for one owner closed.
func (s *MongoDBStore) CloseOpenedFile(userID, sessionID, filePath string) error {
	if err := requireOwnerID("opened file", userID, sessionID); err != nil {
		return err
	}
	ctx, cancel := s.opCtx()
	defer cancel()

	ids := []string{
		openedFileMongoID(userID, sessionID, filePath),
		legacyOpenedFileMongoID(sessionID, filePath),
	}
	now := time.Now()
	for _, id := range ids {
		var doc openedFileDocument
		err := s.openedFilesCollection.FindOne(ctx, bson.M{
			"_id":       id,
			"user_id":   userID,
			"closed_at": bson.M{"$exists": false},
		}).Decode(&doc)
		if err == mongo.ErrNoDocuments {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to query opened file: %w", err)
		}

		file := &model.OpenedFile{}
		if uErr := unmarshalJSONOrBSON(doc.Data, file); uErr == nil {
			file.IsOpen = false
			file.ClosedAt = now
			if data, mErr := json.Marshal(file); mErr == nil {
				doc.Data = string(data)
			}
		}

		_, err = s.openedFilesCollection.UpdateOne(ctx, bson.M{"_id": id, "user_id": userID}, bson.M{
			"$set": bson.M{"closed_at": now, "data": doc.Data},
		})
		if err != nil {
			return fmt.Errorf("failed to close opened file: %w", err)
		}
		return nil
	}
	return nil
}

func (s *MongoDBStore) listOpenedFiles(ctx context.Context, filter bson.M) ([]*model.OpenedFile, error) {
	cursor, err := s.openedFilesCollection.Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("failed to query opened files: %w", err)
	}
	defer cursor.Close(ctx)

	var files []*model.OpenedFile
	for cursor.Next(ctx) {
		var doc openedFileDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode opened file: %w", err)
		}
		file := &model.OpenedFile{}
		if err := unmarshalJSONOrBSON(doc.Data, file); err != nil {
			return nil, fmt.Errorf("failed to unmarshal opened file: %w", err)
		}
		files = append(files, file)
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	sortOpenedFilesByOpenedAtAsc(files)
	return files, nil
}

// GetOpenedFilesBySession returns opened files for a session id. Numeric ids
// that collide across users fail closed.
func (s *MongoDBStore) GetOpenedFilesBySession(sessionID string) ([]*model.OpenedFile, error) {
	ctx, cancel := s.opCtx()
	defer cancel()
	if err := s.errIfAmbiguous(ctx, s.openedFilesCollection, "session_id", "opened_files", sessionID); err != nil {
		return nil, err
	}
	return s.listOpenedFiles(ctx, bson.M{"session_id": sessionID})
}

func (s *MongoDBStore) GetUserOpenedFilesBySession(userID, sessionID string) ([]*model.OpenedFile, error) {
	if err := requireOwnerID("opened file", userID, sessionID); err != nil {
		return nil, err
	}
	ctx, cancel := s.opCtx()
	defer cancel()
	return s.listOpenedFiles(ctx, bson.M{"user_id": userID, "session_id": sessionID})
}

func (s *MongoDBStore) GetCurrentlyOpenedFilesBySession(userID, sessionID string) ([]*model.OpenedFile, error) {
	if err := requireOwnerID("opened file", userID, sessionID); err != nil {
		return nil, err
	}
	ctx, cancel := s.opCtx()
	defer cancel()
	return s.listOpenedFiles(ctx, bson.M{
		"user_id":    userID,
		"session_id": sessionID,
		"closed_at":  bson.M{"$exists": false},
	})
}

// GetAllOpenedFiles returns all opened files
func (s *MongoDBStore) GetAllOpenedFiles() ([]*model.OpenedFile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	cursor, err := s.openedFilesCollection.Find(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("failed to query opened files: %w", err)
	}
	defer cursor.Close(ctx)

	var files []*model.OpenedFile
	for cursor.Next(ctx) {
		var doc openedFileDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode opened file: %w", err)
		}

		file := &model.OpenedFile{}
		if err := unmarshalJSONOrBSON(doc.Data, file); err != nil {
			return nil, fmt.Errorf("failed to unmarshal opened file: %w", err)
		}

		files = append(files, file)
	}

	return files, cursor.Err()
}

// GetOpenedFilesByUser returns opened files for a user sorted by OpenedAt (newest first).
// MongoDB stores full document in Data; we filter by user_id after decode.
func (s *MongoDBStore) GetOpenedFilesByUser(userID string) ([]*model.OpenedFile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	cursor, err := s.openedFilesCollection.Find(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("failed to query opened files: %w", err)
	}
	defer cursor.Close(ctx)

	var files []*model.OpenedFile
	for cursor.Next(ctx) {
		var doc openedFileDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode opened file: %w", err)
		}

		file := &model.OpenedFile{}
		if err := unmarshalJSONOrBSON(doc.Data, file); err != nil {
			return nil, fmt.Errorf("failed to unmarshal opened file: %w", err)
		}

		if file.UserID == userID {
			files = append(files, file)
		}
	}

	if err := cursor.Err(); err != nil {
		return nil, err
	}

	// Sort by OpenedAt descending
	sort.Slice(files, func(i, j int) bool {
		return files[i].OpenedAt.After(files[j].OpenedAt)
	})

	return files, nil
}

// userFileDocument represents a user file metadata document in MongoDB.
// _id is FileID. Top-level user_id/session_id/created_at support indexed queries;
// the full record is JSON-serialized in Data.
type userFileDocument struct {
	ID        string    `bson:"_id"`
	UserID    string    `bson:"user_id"`
	SessionID string    `bson:"session_id"`
	Data      string    `bson:"data"` // JSON serialized UserFile
	CreatedAt time.Time `bson:"created_at"`
}

// decodeUserFiles decodes a cursor of userFileDocument into model.UserFile slice.
func decodeUserFiles(ctx context.Context, cursor *mongo.Cursor) ([]*model.UserFile, error) {
	defer cursor.Close(ctx)
	var files []*model.UserFile
	for cursor.Next(ctx) {
		var doc userFileDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode user file: %w", err)
		}
		f := &model.UserFile{}
		if err := unmarshalJSONOrBSON(doc.Data, f); err != nil {
			return nil, fmt.Errorf("failed to unmarshal user file: %w", err)
		}
		files = append(files, f)
	}
	return files, cursor.Err()
}

// PutUserFile inserts or updates a user file record.
func (s *MongoDBStore) PutUserFile(f *model.UserFile) error {
	if err := validateUserFile(f); err != nil {
		return err
	}

	ctx, cancel := s.opCtx()
	defer cancel()

	if err := s.checkUserFileQuota(ctx, f); err != nil {
		return err
	}

	data, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("failed to marshal user file: %w", err)
	}

	doc := userFileDocument{
		ID:        f.FileID,
		UserID:    f.UserID,
		SessionID: f.SessionID,
		Data:      string(data),
		CreatedAt: f.CreatedAt,
	}

	opts := options.Replace().SetUpsert(true)
	docID := scopedMongoID(f.UserID, f.FileID)
	doc.ID = docID
	if _, err := s.userFilesCollection.ReplaceOne(ctx, bson.M{"_id": docID}, doc, opts); err != nil {
		return fmt.Errorf("failed to store user file: %w", err)
	}
	return nil
}

// GetUserFile returns a single user file by ID, or nil if not found.
func (s *MongoDBStore) GetUserFile(fileID string) (*model.UserFile, error) {
	ctx, cancel := s.opCtx()
	defer cancel()

	var doc userFileDocument
	err := s.userFilesCollection.FindOne(ctx, bson.M{"_id": fileID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query user file: %w", err)
	}
	f := &model.UserFile{}
	if err := unmarshalJSONOrBSON(doc.Data, f); err != nil {
		return nil, fmt.Errorf("failed to unmarshal user file: %w", err)
	}
	return f, nil
}

// GetUserFilesByUser returns all files for a user, newest first.
func (s *MongoDBStore) GetUserFilesByUser(userID string) ([]*model.UserFile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}})
	cursor, err := s.userFilesCollection.Find(ctx, bson.M{"user_id": userID}, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to query user files: %w", err)
	}
	return decodeUserFiles(ctx, cursor)
}

// GetUserFilesBySession returns all files for a session, newest first.
func (s *MongoDBStore) GetUserFilesBySession(sessionID string) ([]*model.UserFile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()
	if err := s.errIfAmbiguous(ctx, s.userFilesCollection, "session_id", "user_files", sessionID); err != nil {
		return nil, err
	}

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}})
	cursor, err := s.userFilesCollection.Find(ctx, bson.M{"session_id": sessionID}, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to query user files: %w", err)
	}
	return decodeUserFiles(ctx, cursor)
}

// GetAllUserFiles returns all user files, newest first.
func (s *MongoDBStore) GetAllUserFiles() ([]*model.UserFile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}})
	cursor, err := s.userFilesCollection.Find(ctx, bson.M{}, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to query user files: %w", err)
	}
	return decodeUserFiles(ctx, cursor)
}

// DeleteUserFile removes a user file metadata record by ID.
func (s *MongoDBStore) DeleteUserFile(fileID string) error {
	ctx, cancel := s.opCtx()
	defer cancel()

	if _, err := s.userFilesCollection.DeleteOne(ctx, bson.M{"_id": fileID}); err != nil {
		return fmt.Errorf("failed to delete user file: %w", err)
	}
	auditDeletion("user_file", fileID, "")
	return nil
}

// DeleteUserFileForUser removes the file owned by userID.
func (s *MongoDBStore) DeleteUserFileForUser(userID, fileID string) error {
	ctx, cancel := s.opCtx()
	defer cancel()

	filter := bson.M{"user_id": userID, "_id": scopedMongoID(userID, fileID)}
	res, err := s.userFilesCollection.DeleteOne(ctx, filter)
	if err != nil {
		return fmt.Errorf("failed to delete user file: %w", err)
	}
	if res.DeletedCount == 0 {
		if _, err := s.userFilesCollection.DeleteOne(ctx, bson.M{"user_id": userID, "_id": fileID}); err != nil {
			return fmt.Errorf("failed to delete user file: %w", err)
		}
	}
	if err := s.RevokeFileGrantsForFile(userID, fileID); err != nil {
		return err
	}
	auditDeletion("user_file", fileID, userID)
	return nil
}

// toolCallDocument represents a tool call document in MongoDB.
// _id is ToolID (our sequential key) so upserts and lookups use ToolID consistently.
type toolCallDocument struct {
	ID         string    `bson:"_id"`          // ToolID, our sequential key
	ToolCallID string    `bson:"tool_call_id"` // LLM's ID (from OpenAI)
	ToolID     string    `bson:"tool_id"`      // same as _id, kept for backward compatibility
	SessionID  string    `bson:"session_id"`
	UserID     string    `bson:"user_id"` // aligns with SQLite; lets DeleteUserData/Verify filter by user
	Data       string    `bson:"data"`    // JSON serialized ToolCall
	CreatedAt  time.Time `bson:"created_at"`
}

// PutToolCall stores a tool call
func (s *MongoDBStore) PutToolCall(toolCall *model.ToolCall) error {
	if err := validateToolCall(toolCall); err != nil {
		return err
	}

	ctx, cancel := s.opCtx()
	defer cancel()

	data, err := json.Marshal(toolCall)
	if err != nil {
		return fmt.Errorf("failed to marshal tool call: %w", err)
	}

	docID := scopedChildMongoID(toolCall.UserID, toolCall.SessionID+"/"+toolCall.MessageID, toolCall.ToolID)
	doc := toolCallDocument{
		ID:         docID,
		ToolCallID: toolCall.ToolCallID,
		ToolID:     toolCall.ToolID,
		SessionID:  toolCall.SessionID,
		UserID:     toolCall.UserID,
		Data:       string(data),
		CreatedAt:  toolCall.CreatedAt,
	}

	opts := options.Replace().SetUpsert(true)
	_, err = s.toolCallsCollection.ReplaceOne(ctx, bson.M{"_id": docID}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to store tool call: %w", err)
	}

	return nil
}

// GetToolCallsBySession returns all tool calls for a session.
//
// Deprecated: numeric session ids are per-user. Use GetUserToolCallsBySession.
func (s *MongoDBStore) GetToolCallsBySession(sessionID string) ([]*model.ToolCall, error) {
	return s.findToolCalls(bson.M{"session_id": sessionID})
}

func (s *MongoDBStore) GetUserToolCallsBySession(userID, sessionID string) ([]*model.ToolCall, error) {
	if strings.TrimSpace(userID) == "" {
		return s.GetToolCallsBySession(sessionID)
	}
	return s.findToolCalls(bson.M{"user_id": userID, "session_id": sessionID})
}

func (s *MongoDBStore) findToolCalls(filter bson.M) ([]*model.ToolCall, error) {
	ctx, cancel := s.opCtx()
	defer cancel()

	cursor, err := s.toolCallsCollection.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query tool calls: %w", err)
	}
	defer cursor.Close(ctx)

	var toolCalls []*model.ToolCall
	for cursor.Next(ctx) {
		var doc toolCallDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode tool call: %w", err)
		}

		tc := &model.ToolCall{}
		if err := unmarshalJSONOrBSON(doc.Data, tc); err != nil {
			return nil, fmt.Errorf("failed to unmarshal tool call: %w", err)
		}

		toolCalls = append(toolCalls, tc)
	}

	return toolCalls, cursor.Err()
}

// GetToolCallByID returns a tool call by its ID (OpenAI's tool_call_id), not by ToolID.
// In MongoDB _id is ToolID; tool_call_id is stored as a separate field for this lookup.
func (s *MongoDBStore) GetToolCallByID(toolCallID string) (*model.ToolCall, error) {
	ctx, cancel := s.opCtx()
	defer cancel()

	var doc toolCallDocument
	err := s.toolCallsCollection.FindOne(ctx, bson.M{"tool_call_id": toolCallID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query tool call: %w", err)
	}

	tc := &model.ToolCall{}
	if err := unmarshalJSONOrBSON(doc.Data, tc); err != nil {
		return nil, fmt.Errorf("failed to unmarshal tool call: %w", err)
	}

	return tc, nil
}

// GetToolCallByToolID returns a tool call by ToolID (sequential ID)
func (s *MongoDBStore) GetToolCallByToolID(toolID string) (*model.ToolCall, error) {
	ctx, cancel := s.opCtx()
	defer cancel()

	if err := s.errIfAmbiguous(ctx, s.toolCallsCollection, "tool_id", "tool_calls", toolID); err != nil {
		return nil, err
	}
	var doc toolCallDocument
	err := s.toolCallsCollection.FindOne(ctx, bson.M{"tool_id": toolID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query tool call by tool ID: %w", err)
	}

	tc := &model.ToolCall{}
	if err := unmarshalJSONOrBSON(doc.Data, tc); err != nil {
		return nil, fmt.Errorf("failed to unmarshal tool call: %w", err)
	}

	return tc, nil
}

// GetAllToolCalls returns all tool calls
func (s *MongoDBStore) GetAllToolCalls() ([]*model.ToolCall, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	cursor, err := s.toolCallsCollection.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query tool calls: %w", err)
	}
	defer cursor.Close(ctx)

	var toolCalls []*model.ToolCall
	for cursor.Next(ctx) {
		var doc toolCallDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode tool call: %w", err)
		}

		tc := &model.ToolCall{}
		if err := unmarshalJSONOrBSON(doc.Data, tc); err != nil {
			return nil, fmt.Errorf("failed to unmarshal tool call: %w", err)
		}

		toolCalls = append(toolCalls, tc)
	}

	return toolCalls, cursor.Err()
}

// UpdateToolCallResponse updates the response for a tool call by ToolID and calculates duration.
// When execErr != nil, sets status=failed and error=execErr.Error().
func (s *MongoDBStore) UpdateToolCallResponse(toolID string, response string, execErr error) error {
	ctx, cancel := s.opCtx()
	defer cancel()

	now := time.Now()

	// First, get the existing tool call to calculate duration (_id is ToolID)
	var doc toolCallDocument
	err := s.toolCallsCollection.FindOne(ctx, bson.M{"_id": toolID}).Decode(&doc)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return fmt.Errorf("tool call not found (PutToolCall may have failed earlier): %w", err)
		}
		return fmt.Errorf("failed to find tool call: %w", err)
	}

	// Unmarshal existing data
	tc := &model.ToolCall{}
	if err := unmarshalJSONOrBSON(doc.Data, tc); err != nil {
		return fmt.Errorf("failed to unmarshal tool call: %w", err)
	}

	// Calculate duration
	durationMs := now.Sub(tc.CreatedAt).Milliseconds()

	// Update the tool call fields
	tc.Response = response
	tc.ResponseLength = len([]rune(response)) // Character count
	tc.DurationMs = durationMs
	tc.UpdatedAt = now
	if execErr != nil {
		tc.Status = model.ToolCallStatusFailed
		tc.Error = execErr.Error()
	} else {
		tc.Status = model.ToolCallStatusSuccess
	}

	// Marshal back to BSON
	data, err := json.Marshal(tc)
	if err != nil {
		return fmt.Errorf("failed to marshal tool call: %w", err)
	}

	// Update document
	doc.Data = string(data)

	opts := options.Replace().SetUpsert(false)
	_, err = s.toolCallsCollection.ReplaceOne(ctx, bson.M{"_id": toolID}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to update tool call response: %w", err)
	}

	return nil
}

func (s *MongoDBStore) UpdateUserToolCallResponse(userID, sessionID, toolID string, response string, execErr error) error {
	ctx, cancel := s.opCtx()
	defer cancel()

	now := time.Now()
	var doc toolCallDocument
	err := s.toolCallsCollection.FindOne(ctx, bson.M{"user_id": userID, "session_id": sessionID, "tool_id": toolID}).Decode(&doc)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return fmt.Errorf("tool call not found (PutToolCall may have failed earlier): %w", err)
		}
		return fmt.Errorf("failed to find tool call: %w", err)
	}
	tc := &model.ToolCall{}
	if err := unmarshalJSONOrBSON(doc.Data, tc); err != nil {
		return fmt.Errorf("failed to unmarshal tool call: %w", err)
	}
	tc.Response = response
	tc.ResponseLength = len([]rune(response))
	tc.DurationMs = now.Sub(tc.CreatedAt).Milliseconds()
	tc.UpdatedAt = now
	if execErr != nil {
		tc.Status = model.ToolCallStatusFailed
		tc.Error = execErr.Error()
	} else {
		tc.Status = model.ToolCallStatusSuccess
	}
	data, err := json.Marshal(tc)
	if err != nil {
		return fmt.Errorf("failed to marshal tool call: %w", err)
	}
	doc.Data = string(data)
	_, err = s.toolCallsCollection.ReplaceOne(ctx, bson.M{"_id": doc.ID}, doc, options.Replace().SetUpsert(false))
	if err != nil {
		return fmt.Errorf("failed to update tool call response: %w", err)
	}
	return nil
}

func (s *MongoDBStore) UpdateMessageToolCallResponse(userID, sessionID, messageID, toolID string, response string, execErr error) error {
	ctx, cancel := s.opCtx()
	defer cancel()

	now := time.Now()
	messageID = strings.TrimSpace(messageID)
	docID := scopedChildMongoID(userID, sessionID+"/"+messageID, toolID)
	var doc toolCallDocument
	err := s.toolCallsCollection.FindOne(ctx, bson.M{"_id": docID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		cursor, ferr := s.toolCallsCollection.Find(ctx, bson.M{"user_id": userID, "session_id": sessionID, "tool_id": toolID})
		if ferr != nil {
			return fmt.Errorf("failed to find tool call: %w", ferr)
		}
		defer cursor.Close(ctx)
		found := false
		for cursor.Next(ctx) {
			var next toolCallDocument
			if err := cursor.Decode(&next); err != nil {
				return fmt.Errorf("failed to decode tool call: %w", err)
			}
			candidate := &model.ToolCall{}
			if err := unmarshalJSONOrBSON(next.Data, candidate); err != nil {
				return fmt.Errorf("failed to unmarshal tool call: %w", err)
			}
			if messageID == "" || candidate.MessageID == messageID {
				doc = next
				found = true
				if candidate.MessageID == messageID {
					break
				}
			}
		}
		if !found {
			return fmt.Errorf("tool call not found (PutToolCall may have failed earlier): %w", mongo.ErrNoDocuments)
		}
	} else if err != nil {
		return fmt.Errorf("failed to find tool call: %w", err)
	}

	tc := &model.ToolCall{}
	if err := unmarshalJSONOrBSON(doc.Data, tc); err != nil {
		return fmt.Errorf("failed to unmarshal tool call: %w", err)
	}
	tc.Response = response
	tc.ResponseLength = len([]rune(response))
	tc.DurationMs = now.Sub(tc.CreatedAt).Milliseconds()
	tc.UpdatedAt = now
	if execErr != nil {
		tc.Status = model.ToolCallStatusFailed
		tc.Error = execErr.Error()
	} else {
		tc.Status = model.ToolCallStatusSuccess
	}
	data, err := json.Marshal(tc)
	if err != nil {
		return fmt.Errorf("failed to marshal tool call: %w", err)
	}
	doc.Data = string(data)
	_, err = s.toolCallsCollection.ReplaceOne(ctx, bson.M{"_id": doc.ID}, doc, options.Replace().SetUpsert(false))
	if err != nil {
		return fmt.Errorf("failed to update tool call response: %w", err)
	}
	return nil
}

// summarizationLogDocument represents a summarization log document in MongoDB
type summarizationLogDocument struct {
	ID        string    `bson:"_id"`
	SessionID string    `bson:"session_id"`
	UserID    string    `bson:"user_id"` // aligns with SQLite; lets DeleteUserData/Verify filter by user
	Data      string    `bson:"data"`    // JSON serialized SummarizationLog
	CreatedAt time.Time `bson:"created_at"`
}

// PutSummarizationLog stores a summarization log
func (s *MongoDBStore) PutSummarizationLog(log *model.SummarizationLog) error {
	if log == nil {
		return fmt.Errorf("log cannot be nil")
	}

	ctx, cancel := s.opCtx()
	defer cancel()

	data, err := json.Marshal(log)
	if err != nil {
		return fmt.Errorf("failed to marshal summarization log: %w", err)
	}

	// Key by LogID, identical to the SQLite primary key, so the same log upserts
	// to the same document on both backends (contract parity).
	id := log.LogID
	doc := summarizationLogDocument{
		ID:        id,
		SessionID: log.SessionID,
		UserID:    log.UserID,
		Data:      string(data),
		CreatedAt: log.CreatedAt,
	}

	opts := options.Replace().SetUpsert(true)
	_, err = s.summarizationLogsCollection.ReplaceOne(ctx, bson.M{"_id": id}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to store summarization log: %w", err)
	}

	return nil
}

// GetSummarizationLogsBySession returns all summarization logs for a session
func (s *MongoDBStore) GetSummarizationLogsBySession(sessionID string) ([]*model.SummarizationLog, error) {
	ctx, cancel := s.opCtx()
	defer cancel()
	if err := s.errIfAmbiguous(ctx, s.summarizationLogsCollection, "session_id", "summarization_logs", sessionID); err != nil {
		return nil, err
	}
	return s.listSummarizationLogs(ctx, bson.M{"session_id": sessionID})
}

func (s *MongoDBStore) GetUserSummarizationLogsBySession(userID, sessionID string) ([]*model.SummarizationLog, error) {
	if err := requireOwnerID("summarization log", userID, sessionID); err != nil {
		return nil, err
	}
	ctx, cancel := s.opCtx()
	defer cancel()
	return s.listSummarizationLogs(ctx, bson.M{"user_id": userID, "session_id": sessionID})
}

func (s *MongoDBStore) listSummarizationLogs(ctx context.Context, filter bson.M) ([]*model.SummarizationLog, error) {
	// Newest first, matching the SQLite backend (contract parity).
	cursor, err := s.summarizationLogsCollection.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query summarization logs: %w", err)
	}
	defer cursor.Close(ctx)

	var logs []*model.SummarizationLog
	for cursor.Next(ctx) {
		var doc summarizationLogDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode summarization log: %w", err)
		}

		log := &model.SummarizationLog{}
		if err := unmarshalJSONOrBSON(doc.Data, log); err != nil {
			return nil, fmt.Errorf("failed to unmarshal summarization log: %w", err)
		}

		logs = append(logs, log)
	}

	return logs, cursor.Err()
}

// GetAllSummarizationLogs returns all summarization logs
func (s *MongoDBStore) GetAllSummarizationLogs() ([]*model.SummarizationLog, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	cursor, err := s.summarizationLogsCollection.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query summarization logs: %w", err)
	}
	defer cursor.Close(ctx)

	var logs []*model.SummarizationLog
	for cursor.Next(ctx) {
		var doc summarizationLogDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode summarization log: %w", err)
		}

		log := &model.SummarizationLog{}
		if err := unmarshalJSONOrBSON(doc.Data, log); err != nil {
			return nil, fmt.Errorf("failed to unmarshal summarization log: %w", err)
		}

		logs = append(logs, log)
	}

	return logs, cursor.Err()
}

// ============================================================================
// Route traces (Core decision/forward DAGs)
// ============================================================================

// routeTraceDocument represents a route trace document in MongoDB. The full DAG
// is JSON-serialized into Data; SessionID/UserID are denormalized for indexed
// lookups, mirroring the SQLite columns for contract parity.
type routeTraceDocument struct {
	ID        string    `bson:"_id"`
	SessionID string    `bson:"session_id"`
	UserID    string    `bson:"user_id"`
	Status    string    `bson:"status"`
	Data      string    `bson:"data"`
	CreatedAt time.Time `bson:"created_at"`
}

// PutRouteTrace upserts a route trace keyed by TraceID.
func (s *MongoDBStore) PutRouteTrace(trace *model.RouteTrace) error {
	if trace == nil {
		return fmt.Errorf("route trace cannot be nil")
	}

	ctx, cancel := s.opCtx()
	defer cancel()

	data, err := json.Marshal(trace)
	if err != nil {
		return fmt.Errorf("failed to marshal route trace: %w", err)
	}

	doc := routeTraceDocument{
		ID:        trace.TraceID,
		SessionID: trace.SessionID,
		UserID:    trace.UserID,
		Status:    trace.Status,
		Data:      string(data),
		CreatedAt: trace.CreatedAt,
	}

	opts := options.Replace().SetUpsert(true)
	_, err = s.routeTracesCollection.ReplaceOne(ctx, bson.M{"_id": trace.TraceID}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to store route trace: %w", err)
	}
	return nil
}

// GetRouteTraceByID returns the trace by id, or (nil, nil) when not found.
func (s *MongoDBStore) GetRouteTraceByID(traceID string) (*model.RouteTrace, error) {
	ctx, cancel := s.opCtx()
	defer cancel()

	if err := s.errIfAmbiguous(ctx, s.routeTracesCollection, "_id", "route_traces", traceID); err != nil {
		return nil, err
	}
	var doc routeTraceDocument
	err := s.routeTracesCollection.FindOne(ctx, bson.M{"_id": traceID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query route trace: %w", err)
	}
	trace := &model.RouteTrace{}
	if err := unmarshalJSONOrBSON(doc.Data, trace); err != nil {
		return nil, fmt.Errorf("failed to unmarshal route trace: %w", err)
	}
	return trace, nil
}

// GetRouteTracesBySession returns all traces for a session, newest first.
func (s *MongoDBStore) GetRouteTracesBySession(sessionID string) ([]*model.RouteTrace, error) {
	return s.queryRouteTraces(bson.M{"session_id": sessionID})
}

func (s *MongoDBStore) GetUserRouteTracesBySession(userID, sessionID string) ([]*model.RouteTrace, error) {
	return s.queryRouteTraces(bson.M{"user_id": userID, "session_id": sessionID})
}

// GetRouteTracesByUser returns all traces for a user, newest first.
func (s *MongoDBStore) GetRouteTracesByUser(userID string) ([]*model.RouteTrace, error) {
	return s.queryRouteTraces(bson.M{"user_id": userID})
}

// GetAllRouteTraces returns all traces across all sessions, newest first.
func (s *MongoDBStore) GetAllRouteTraces() ([]*model.RouteTrace, error) {
	return s.queryRouteTraces(bson.M{})
}

// queryRouteTraces runs a filter and decodes the matching traces, newest first.
func (s *MongoDBStore) queryRouteTraces(filter bson.M) ([]*model.RouteTrace, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	cursor, err := s.routeTracesCollection.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query route traces: %w", err)
	}
	defer cursor.Close(ctx)

	var traces []*model.RouteTrace
	for cursor.Next(ctx) {
		var doc routeTraceDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode route trace: %w", err)
		}
		trace := &model.RouteTrace{}
		if err := unmarshalJSONOrBSON(doc.Data, trace); err != nil {
			return nil, fmt.Errorf("failed to unmarshal route trace: %w", err)
		}
		traces = append(traces, trace)
	}
	return traces, cursor.Err()
}

// ============================================================================
// Reviews (human-in-the-loop)
// ============================================================================

// reviewDocument represents a review request in MongoDB. The full request is
// JSON-serialized into Data; user_id/status/created_at are denormalized for the
// pending-list query, mirroring the SQLite columns for contract parity.
type reviewDocument struct {
	ID        string    `bson:"_id"`
	SessionID string    `bson:"session_id"`
	UserID    string    `bson:"user_id"`
	Status    string    `bson:"status"`
	Data      string    `bson:"data"`
	CreatedAt time.Time `bson:"created_at"`
}

// PutReviewRequest upserts a review request keyed by ID.
func (s *MongoDBStore) PutReviewRequest(r *model.ReviewRequest) error {
	if r == nil {
		return fmt.Errorf("review request cannot be nil")
	}
	if r.ID == "" {
		return fmt.Errorf("review request must have an ID")
	}

	ctx, cancel := s.opCtx()
	defer cancel()

	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now()
	}
	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("failed to marshal review request: %w", err)
	}

	doc := reviewDocument{
		ID:        r.ID,
		SessionID: r.SessionID,
		UserID:    r.UserID,
		Status:    string(r.Status),
		Data:      string(data),
		CreatedAt: r.CreatedAt,
	}

	opts := options.Replace().SetUpsert(true)
	_, err = s.reviewsCollection.ReplaceOne(ctx, bson.M{"_id": r.ID}, doc, opts)
	if err != nil {
		return fmt.Errorf("failed to store review request: %w", err)
	}
	return nil
}

// GetReviewRequest returns the review request by id, or (nil, nil) when absent.
func (s *MongoDBStore) GetReviewRequest(id string) (*model.ReviewRequest, error) {
	ctx, cancel := s.opCtx()
	defer cancel()

	var doc reviewDocument
	err := s.reviewsCollection.FindOne(ctx, bson.M{"_id": id}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query review request: %w", err)
	}
	r := &model.ReviewRequest{}
	if err := unmarshalJSONOrBSON(doc.Data, r); err != nil {
		return nil, fmt.Errorf("failed to unmarshal review request: %w", err)
	}
	return r, nil
}

// ListPendingReviews returns pending review requests newest first. userID == ""
// returns pending requests across all users.
func (s *MongoDBStore) ListPendingReviews(userID string) ([]*model.ReviewRequest, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	filter := bson.M{"status": string(model.ReviewPending)}
	if userID != "" {
		filter["user_id"] = userID
	}
	cursor, err := s.reviewsCollection.Find(ctx, filter,
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to query pending reviews: %w", err)
	}
	defer cursor.Close(ctx)

	var reqs []*model.ReviewRequest
	for cursor.Next(ctx) {
		var doc reviewDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode review request: %w", err)
		}
		r := &model.ReviewRequest{}
		if err := unmarshalJSONOrBSON(doc.Data, r); err != nil {
			return nil, fmt.Errorf("failed to unmarshal review request: %w", err)
		}
		reqs = append(reqs, r)
	}
	return reqs, cursor.Err()
}

// ============================================================================
// Persistent task schedules
// ============================================================================

type taskScheduleDocument struct {
	ID         string    `bson:"_id"`
	ScheduleID string    `bson:"schedule_id"`
	UserID     string    `bson:"user_id"`
	SessionID  string    `bson:"session_id"`
	Status     string    `bson:"status"`
	NextRunAt  time.Time `bson:"next_run_at"`
	CreatedAt  time.Time `bson:"created_at"`
	UpdatedAt  time.Time `bson:"updated_at"`
	Data       string    `bson:"data"`
}

type taskScheduleRunDocument struct {
	ID          string    `bson:"_id"`
	ScheduleID  string    `bson:"schedule_id"`
	UserID      string    `bson:"user_id"`
	Status      string    `bson:"status"`
	StartedAt   time.Time `bson:"started_at"`
	CompletedAt time.Time `bson:"completed_at,omitempty"`
	Data        string    `bson:"data"`
}

func (s *MongoDBStore) PutTaskSchedule(schedule *model.TaskSchedule) error {
	if err := schedule.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(schedule)
	if err != nil {
		return fmt.Errorf("failed to marshal task schedule: %w", err)
	}
	docID := scopedMongoID(schedule.UserID, schedule.ScheduleID)
	doc := taskScheduleDocument{
		ID: docID, ScheduleID: schedule.ScheduleID, UserID: schedule.UserID, SessionID: schedule.SessionID,
		Status: string(schedule.Status), NextRunAt: schedule.NextRunAt,
		CreatedAt: schedule.CreatedAt, UpdatedAt: schedule.UpdatedAt, Data: string(data),
	}
	ctx, cancel := s.opCtx()
	defer cancel()
	_, err = s.taskSchedulesCollection.ReplaceOne(
		ctx, bson.M{"_id": docID}, doc, options.Replace().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("failed to store task schedule: %w", err)
	}
	return nil
}

func (s *MongoDBStore) GetTaskSchedule(scheduleID string) (*model.TaskSchedule, error) {
	ctx, cancel := s.opCtx()
	defer cancel()
	if err := s.errIfAmbiguous(ctx, s.taskSchedulesCollection, "schedule_id", "task_schedules", scheduleID); err != nil {
		return nil, err
	}
	var doc taskScheduleDocument
	err := s.taskSchedulesCollection.FindOne(ctx, bson.M{"schedule_id": scheduleID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		err = s.taskSchedulesCollection.FindOne(ctx, bson.M{"_id": scheduleID}).Decode(&doc)
	}
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query task schedule: %w", err)
	}
	schedule := &model.TaskSchedule{}
	if err := unmarshalJSONOrBSON(doc.Data, schedule); err != nil {
		return nil, fmt.Errorf("failed to unmarshal task schedule: %w", err)
	}
	return schedule, nil
}

func (s *MongoDBStore) ListTaskSchedules(userID string) ([]*model.TaskSchedule, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()
	filter := bson.M{}
	if userID != "" {
		filter["user_id"] = userID
	}
	cursor, err := s.taskSchedulesCollection.Find(
		ctx, filter,
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list task schedules: %w", err)
	}
	defer cursor.Close(ctx)

	var schedules []*model.TaskSchedule
	for cursor.Next(ctx) {
		var doc taskScheduleDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode task schedule: %w", err)
		}
		schedule := &model.TaskSchedule{}
		if err := unmarshalJSONOrBSON(doc.Data, schedule); err != nil {
			return nil, fmt.Errorf("failed to unmarshal task schedule: %w", err)
		}
		schedules = append(schedules, schedule)
	}
	return schedules, cursor.Err()
}

func (s *MongoDBStore) DeleteTaskSchedule(userID, scheduleID string) error {
	if err := requireOwnerID("task schedule", userID, scheduleID); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()
	if _, err := s.taskScheduleRunsCollection.DeleteMany(ctx, bson.M{"user_id": userID, "schedule_id": scheduleID}); err != nil {
		return fmt.Errorf("failed to delete task schedule runs: %w", err)
	}
	if _, err := s.taskSchedulesCollection.DeleteMany(ctx, bson.M{"user_id": userID, "$or": []bson.M{
		{"_id": scopedMongoID(userID, scheduleID)},
		{"_id": scheduleID},
		{"schedule_id": scheduleID},
	}}); err != nil {
		return fmt.Errorf("failed to delete task schedule: %w", err)
	}
	auditDeletion("task_schedule", scheduleID, userID)
	return nil
}

func (s *MongoDBStore) PutTaskScheduleRun(run *model.TaskScheduleRun) error {
	if run == nil || strings.TrimSpace(run.RunID) == "" || strings.TrimSpace(run.ScheduleID) == "" {
		return fmt.Errorf("run_id and schedule_id are required")
	}
	if strings.TrimSpace(run.UserID) == "" {
		return fmt.Errorf("run user_id is required")
	}
	data, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("failed to marshal task schedule run: %w", err)
	}
	doc := taskScheduleRunDocument{
		ID: run.RunID, ScheduleID: run.ScheduleID, UserID: run.UserID, Status: string(run.Status),
		StartedAt: run.StartedAt, CompletedAt: run.CompletedAt, Data: string(data),
	}
	ctx, cancel := s.opCtx()
	defer cancel()
	_, err = s.taskScheduleRunsCollection.ReplaceOne(
		ctx, bson.M{"_id": run.RunID}, doc, options.Replace().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("failed to store task schedule run: %w", err)
	}
	return nil
}

func (s *MongoDBStore) ListTaskScheduleRuns(userID, scheduleID string, limit int) ([]*model.TaskScheduleRun, error) {
	if err := requireOwnerID("task schedule run", userID, scheduleID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()
	cursor, err := s.taskScheduleRunsCollection.Find(
		ctx, bson.M{"user_id": userID, "schedule_id": scheduleID},
		options.Find().
			SetSort(bson.D{{Key: "started_at", Value: -1}, {Key: "_id", Value: -1}}).
			SetLimit(int64(limit)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list task schedule runs: %w", err)
	}
	defer cursor.Close(ctx)

	var runs []*model.TaskScheduleRun
	for cursor.Next(ctx) {
		var doc taskScheduleRunDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode task schedule run: %w", err)
		}
		run := &model.TaskScheduleRun{}
		if err := unmarshalJSONOrBSON(doc.Data, run); err != nil {
			return nil, fmt.Errorf("failed to unmarshal task schedule run: %w", err)
		}
		runs = append(runs, run)
	}
	return runs, cursor.Err()
}

func (s *MongoDBStore) FinishTaskScheduleRun(schedule *model.TaskSchedule, run *model.TaskScheduleRun) error {
	if err := s.PutTaskScheduleRun(run); err != nil {
		return err
	}
	if err := s.PutTaskSchedule(schedule); err != nil {
		return err
	}
	return nil
}

// ============================================================================
// Durable Core workflows
// ============================================================================

type workflowRunDocument struct {
	ID        string    `bson:"_id"`
	UserID    string    `bson:"user_id"`
	SessionID string    `bson:"session_id"`
	Status    string    `bson:"status"`
	CreatedAt time.Time `bson:"created_at"`
	UpdatedAt time.Time `bson:"updated_at"`
	Data      string    `bson:"data"`
}

func (s *MongoDBStore) PutWorkflowRun(workflow *model.WorkflowRun) error {
	if _, err := workflow.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(workflow)
	if err != nil {
		return fmt.Errorf("failed to marshal workflow run: %w", err)
	}
	docID := scopedMongoID(workflow.UserID, workflow.WorkflowID)
	doc := workflowRunDocument{
		ID: docID, UserID: workflow.UserID, SessionID: workflow.SessionID,
		Status: string(workflow.Status), CreatedAt: workflow.CreatedAt,
		UpdatedAt: workflow.UpdatedAt, Data: string(data),
	}
	ctx, cancel := s.opCtx()
	defer cancel()
	_, err = s.workflowRunsCollection.ReplaceOne(
		ctx, bson.M{"_id": docID}, doc, options.Replace().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("failed to store workflow run: %w", err)
	}
	return nil
}

func (s *MongoDBStore) GetWorkflowRun(workflowID string) (*model.WorkflowRun, error) {
	ctx, cancel := s.opCtx()
	defer cancel()
	var doc workflowRunDocument
	err := s.workflowRunsCollection.FindOne(ctx, bson.M{"_id": workflowID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query workflow run: %w", err)
	}
	workflow := &model.WorkflowRun{}
	if err := unmarshalJSONOrBSON(doc.Data, workflow); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow run: %w", err)
	}
	return workflow, nil
}

func (s *MongoDBStore) ListWorkflowRuns(userID string, limit int) ([]*model.WorkflowRun, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	filter := bson.M{}
	if userID != "" {
		filter["user_id"] = userID
	}
	ctx, cancel := s.opCtx()
	defer cancel()
	cursor, err := s.workflowRunsCollection.Find(
		ctx, filter,
		options.Find().
			SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}).
			SetLimit(int64(limit)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list workflow runs: %w", err)
	}
	defer cursor.Close(ctx)

	var workflows []*model.WorkflowRun
	for cursor.Next(ctx) {
		var doc workflowRunDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("failed to decode workflow run: %w", err)
		}
		workflow := &model.WorkflowRun{}
		if err := unmarshalJSONOrBSON(doc.Data, workflow); err != nil {
			return nil, fmt.Errorf("failed to unmarshal workflow run: %w", err)
		}
		workflows = append(workflows, workflow)
	}
	return workflows, cursor.Err()
}

func (s *MongoDBStore) admitBook() *admissionMem {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.admission == nil {
		s.admission = newAdmissionMem()
	}
	return s.admission
}

func (s *MongoDBStore) AdmitSessionRun(in model.SessionRunInput) (model.SessionAdmitResult, error) {
	return s.admitBook().AdmitSessionRun(in)
}
func (s *MongoDBStore) ClaimHeadSessionRun(userID, sessionID, workerID string) (*model.SessionRun, error) {
	return s.admitBook().ClaimHeadSessionRun(userID, sessionID, workerID)
}
func (s *MongoDBStore) HeartbeatSessionRun(userID, sessionID, runID, workerID string, fence int64) error {
	return s.admitBook().HeartbeatSessionRun(userID, sessionID, runID, workerID, fence)
}
func (s *MongoDBStore) FinalizeSessionRun(userID, sessionID, runID string, fence int64, status, errText string) error {
	return s.admitBook().FinalizeSessionRun(userID, sessionID, runID, fence, status, errText)
}
func (s *MongoDBStore) SnapshotSessionExecution(userID, sessionID string) (model.SessionExecutionSnapshot, error) {
	return s.admitBook().SnapshotSessionExecution(userID, sessionID)
}
func (s *MongoDBStore) GetSessionRun(userID, sessionID, runID string) (*model.SessionRun, error) {
	return s.admitBook().GetSessionRun(userID, sessionID, runID)
}

// Ensure MongoDBStore implements model.SessionStore and debuger.DebugStore
var (
	_ model.SessionStore = (*MongoDBStore)(nil)
	_ debuger.DebugStore = (*MongoDBStore)(nil)
)

// ============================================================================
// Maintenance (Maintainer interface)
// ============================================================================

// Backup is not supported for MongoDB from inside the application — use
// mongodump/mongorestore (or cluster snapshots) against the deployment instead.
// Implements Maintainer.
func (s *MongoDBStore) Backup(w io.Writer) error {
	return fmt.Errorf("%w: use mongodump against %s", ErrBackupUnsupported, redactURI(s.uri))
}

// Verify scans for orphaned child documents (messages, tool calls, opened
// files, route traces, summarization logs whose session is gone; user files
// whose user is gone). Implements Maintainer. Intended for the debug dashboard
// and operational checks.
func (s *MongoDBStore) Verify() ([]Issue, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*s.opTimeout)
	defer cancel()

	sessionIDs, err := s.collection.Distinct(ctx, "_id", bson.M{})
	if err != nil {
		return nil, fmt.Errorf("store: verify: list sessions: %w", err)
	}
	userIDs, err := s.usersCollection.Distinct(ctx, "_id", bson.M{})
	if err != nil {
		return nil, fmt.Errorf("store: verify: list users: %w", err)
	}
	scheduleIDs, err := s.taskSchedulesCollection.Distinct(ctx, "_id", bson.M{})
	if err != nil {
		return nil, fmt.Errorf("store: verify: list task schedules: %w", err)
	}

	var issues []Issue
	orphanScan := func(coll *mongo.Collection, parentField string, parents []interface{}, issueType, detail string) error {
		cursor, err := coll.Find(ctx, bson.M{parentField: bson.M{"$nin": parents}},
			options.Find().SetProjection(bson.M{"_id": 1}))
		if err != nil {
			return fmt.Errorf("store: verify %s: %w", issueType, err)
		}
		defer cursor.Close(ctx)
		for cursor.Next(ctx) {
			var doc struct {
				ID string `bson:"_id"`
			}
			if err := cursor.Decode(&doc); err != nil {
				continue
			}
			issues = append(issues, Issue{Type: issueType, ID: doc.ID, Detail: detail})
		}
		return cursor.Err()
	}

	checks := []struct {
		coll      *mongo.Collection
		field     string
		parents   []interface{}
		issueType string
		detail    string
	}{
		{s.messagesCollection, "session_id", sessionIDs, "orphaned_message", "message references a session that no longer exists"},
		{s.toolCallsCollection, "session_id", sessionIDs, "orphaned_tool_call", "tool call references a session that no longer exists"},
		{s.openedFilesCollection, "session_id", sessionIDs, "orphaned_opened_file", "opened file references a session that no longer exists"},
		{s.routeTracesCollection, "session_id", sessionIDs, "orphaned_route_trace", "route trace references a session that no longer exists"},
		{s.workflowRunsCollection, "session_id", sessionIDs, "orphaned_workflow_run", "workflow references a session that no longer exists"},
		{s.summarizationLogsCollection, "session_id", sessionIDs, "orphaned_summarization_log", "summarization log references a session that no longer exists"},
		{s.userFilesCollection, "user_id", userIDs, "orphaned_user_file", "user file references a user that no longer exists"},
		{s.taskSchedulesCollection, "session_id", sessionIDs, "orphaned_task_schedule", "task schedule references a session that no longer exists"},
		{s.taskScheduleRunsCollection, "schedule_id", scheduleIDs, "orphaned_task_schedule_run", "task schedule run references a schedule that no longer exists"},
	}
	for _, c := range checks {
		if err := orphanScan(c.coll, c.field, c.parents, c.issueType, c.detail); err != nil {
			return nil, err
		}
	}
	return issues, nil
}

func (s *MongoDBStore) FindSessionRun(userID, sessionID, key string) (*model.SessionRun, error) {
	return s.admitBook().FindSessionRun(userID, sessionID, key)
}

func (s *MongoDBStore) AdmitSessionRunContext(ctx context.Context, in model.SessionRunInput) (model.SessionAdmitResult, error) {
	if err := ctx.Err(); err != nil {
		return model.SessionAdmitResult{}, err
	}
	return s.admitBook().AdmitSessionRun(in)
}
