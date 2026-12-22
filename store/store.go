package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ghiac/agentize/debuger"
	"github.com/ghiac/agentize/model"
)

// Store is the single, complete persistence interface for Agentize. Every
// backend — SQLite, MongoDB, PostgreSQL, and the cached wrapper (DBStore) —
// implements ALL of it, enforced at compile time below.
//
// The behavior of each method is part of the contract: the backends MUST be
// observationally identical so that switching between SQLite, MongoDB, and
// PostgreSQL is transparent. The conformance test suite (conformance_test.go)
// runs the same assertions against every backend to guarantee this.
//
// Contract that ALL backends guarantee:
//   - Optional "get by id" lookups — GetUser, GetCoreSession, GetUserFile,
//     GetToolCallByID, GetToolCallByToolID — return (nil, nil) when the entity
//     does not exist; they do NOT return an error for "not found".
//   - Get(sessionID) returns an error when the session does not exist, because a
//     session is required by its callers (this is the one deliberate exception
//     to the rule above).
//   - Put* methods are upserts: insert when absent, replace when present, keyed
//     by the entity's primary id.
//   - List/Get*By* orderings are fixed and documented on each method; both
//     backends sort identically.
//   - Timestamps round-trip at one-second precision on every backend.
//   - Visited-node tracking is user-scoped and in-memory only (never persisted),
//     identically on every backend.
type Store interface {
	model.FileOperationStore
	PutFileGrant(*model.FileGrant) error
	GetFileGrant(string) (*model.FileGrant, error)
	GetActiveFileGrant(owner, fileID, grantee string) (*model.FileGrant, error)
	ListFileGrantsByOwnerFile(owner, fileID string) ([]*model.FileGrant, error)
	ListFileGrantsByGrantee(grantee string) ([]*model.FileGrant, error)
	RevokeFileGrant(grantID, owner string) error
	RevokeFileGrantsForFile(owner, fileID string) error
	RevokeTicketFileGrants(owner, fileID, ticketID string) error
	// Sessions: Get, Put, Delete, List, GetNextSessionSeq.
	model.SessionStore
	// Read/aggregate operations and DeleteUserData used by the debug UI.
	debuger.DebugStore

	// --- Core (per-user singleton) sessions ---

	// GetCoreSession returns the user's core session, or (nil, nil) if none.
	GetCoreSession(userID string) (*model.Session, error)
	// PutCoreSession upserts the user's single core session.
	PutCoreSession(session *model.Session) error

	// --- Writers not covered by DebugStore ---

	PutUser(user *model.User) error
	GetOrCreateUser(userID string) (*model.User, error)
	PutMessage(message *model.Message) error
	// PutMessages stores a batch of messages in one round trip (SQLite: one
	// transaction; MongoDB: one bulk write). All-or-nothing on SQLite.
	PutMessages(messages []*model.Message) error
	// GetMessagesBySessionPage returns one page of a session's messages, newest
	// first (limit <= 0 defaults to an internal page size; offset < 0 → 0).
	// Prefer this over the unbounded read path for sessions that grow large.
	GetMessagesBySessionPage(sessionID string, limit, offset int) ([]*model.Message, error)
	// GetUserMessagesBySessionPage is GetMessagesBySessionPage scoped to userID.
	GetUserMessagesBySessionPage(userID, sessionID string, limit, offset int) ([]*model.Message, error)
	// GetUserMessagesBySession is the unbounded user-scoped read. Prefer the
	// paged variant for large sessions.
	GetUserMessagesBySession(userID, sessionID string) ([]*model.Message, error)
	AddOpenedFile(openedFile *model.OpenedFile) error
	// CloseOpenedFile marks the currently-open record for
	// (userID, sessionID, filePath) closed. userID is required: numeric session
	// ids collide across owners. It is a no-op when the file is not currently open.
	CloseOpenedFile(userID, sessionID, filePath string) error
	// GetCurrentlyOpenedFilesBySession returns still-open files for one owner's
	// session, oldest first. userID is required.
	GetCurrentlyOpenedFilesBySession(userID, sessionID string) ([]*model.OpenedFile, error)
	PutUserFile(f *model.UserFile) error
	// GetUserFile returns the file by id, or (nil, nil) when not found.
	GetUserFile(fileID string) (*model.UserFile, error)
	// GetUserFileForUser looks up a file owned by userID. Required for per-user
	// numeric FileIDs that are not globally unique.
	GetUserFileForUser(userID, fileID string) (*model.UserFile, error)
	DeleteUserFile(fileID string) error
	// DeleteUserFileForUser removes the file owned by userID. Required when
	// numeric FileIDs collide across users.
	DeleteUserFileForUser(userID, fileID string) error
	PutToolCall(toolCall *model.ToolCall) error
	UpdateToolCallResponse(toolID string, response string, execErr error) error
	UpdateUserToolCallResponse(userID, sessionID, toolID string, response string, execErr error) error
	// UpdateMessageToolCallResponse updates one per-message tool id. ToolID is
	// unique only inside (user, session, message); a global lookup by ToolID
	// is ambiguous after the second assistant message.
	UpdateMessageToolCallResponse(userID, sessionID, messageID, toolID string, response string, execErr error) error

	// PutRouteTrace upserts a Core routing-decision DAG for one user message.
	// The read side lives on debuger.DebugStore (GetRouteTrace* / GetAllRouteTraces).
	PutRouteTrace(trace *model.RouteTrace) error

	// --- Human-in-the-loop reviews (review.Store; see review/ + chapter 10) ---

	// PutReviewRequest upserts a human review request keyed by its ID.
	PutReviewRequest(r *model.ReviewRequest) error
	// GetReviewRequest returns the request by id, or (nil, nil) when absent.
	GetReviewRequest(id string) (*model.ReviewRequest, error)
	// ListPendingReviews returns pending requests newest first; userID == ""
	// returns pending requests across all users.
	ListPendingReviews(userID string) ([]*model.ReviewRequest, error)

	// --- Conversations (user-facing chat identity; linked to one main session) ---

	// GetConversation returns the conversation or an error when it does not exist.
	GetConversation(conversationID string) (*model.Conversation, error)
	// GetUserConversation looks up a conversation owned by userID. Required for
	// per-user numeric ConversationIDs that are not globally unique.
	GetUserConversation(userID, conversationID string) (*model.Conversation, error)
	// PutConversation upserts a conversation keyed by ConversationID.
	PutConversation(conversation *model.Conversation) error
	// DeleteConversation removes the conversation row. It does not delete the
	// linked session; callers that own the full graph should delete sessions first.
	DeleteConversation(conversationID string) error
	DeleteUserConversation(userID, conversationID string) error
	// ListConversations returns the user's conversations, newest UpdatedAt first.
	ListConversations(userID string) ([]*model.Conversation, error)
	// GetConversationBySession returns the conversation attached to sessionID,
	// or (nil, nil) when none exists.
	GetConversationBySession(sessionID string) (*model.Conversation, error)
	// GetUserConversationBySession looks up the conversation attached to a
	// user-owned session. Required when SessionID is a per-user numeric id.
	GetUserConversationBySession(userID, sessionID string) (*model.Conversation, error)
	// GetNextConversationSeq returns the next conversation sequence for a user.
	GetNextConversationSeq(userID string) (int, error)
	// TouchConversationBySession bumps UpdatedAt of the conversation linked to
	// sessionID so last-used ordering stays accurate. It is a no-op when no
	// conversation is attached.
	TouchConversationBySession(sessionID string) error
	TouchUserConversationBySession(userID, sessionID string) error

	// --- Persistent task schedules ---

	// PutTaskSchedule upserts a schedule keyed by ScheduleID.
	PutTaskSchedule(schedule *model.TaskSchedule) error
	// GetTaskSchedule returns the schedule by id, or (nil, nil) when absent.
	GetTaskSchedule(scheduleID string) (*model.TaskSchedule, error)
	// GetUserTaskSchedule looks up a schedule owned by userID.
	GetUserTaskSchedule(userID, scheduleID string) (*model.TaskSchedule, error)
	// ListTaskSchedules returns schedules newest-first. An empty userID lists all
	// schedules (admin/worker use); a non-empty userID enforces owner scoping.
	ListTaskSchedules(userID string) ([]*model.TaskSchedule, error)
	// DeleteTaskSchedule removes the owner's schedule and all of its run history.
	// userID is required: numeric schedule ids collide across owners.
	DeleteTaskSchedule(userID, scheduleID string) error
	// PutTaskScheduleRun upserts one run-history row. run.UserID is required.
	PutTaskScheduleRun(run *model.TaskScheduleRun) error
	// ListTaskScheduleRuns returns newest runs first for one owner. userID is
	// required. limit <= 0 uses a safe default.
	ListTaskScheduleRuns(userID, scheduleID string, limit int) ([]*model.TaskScheduleRun, error)
	// FinishTaskScheduleRun persists the completed run and parent schedule in
	// one transaction so history and LastRunStatus cannot diverge.
	FinishTaskScheduleRun(schedule *model.TaskSchedule, run *model.TaskScheduleRun) error

	// --- Durable deterministic Core workflows ---

	// PutWorkflowRun upserts a workflow and its complete task DAG.
	// Read methods live on debuger.DebugStore.
	PutWorkflowRun(workflow *model.WorkflowRun) error
	// GetUserWorkflowRun looks up a workflow owned by userID.
	GetUserWorkflowRun(userID, workflowID string) (*model.WorkflowRun, error)

	// --- Durable session admission (FIFO per owner+session) ---

	// AdmitSessionRun persists one input before execution. A repeated idempotency
	// key returns the existing run. A full queue returns ErrSessionQueueFull and
	// stores nothing.
	AdmitSessionRun(in model.SessionRunInput) (model.SessionAdmitResult, error)
	AdmitSessionRunContext(context.Context, model.SessionRunInput) (model.SessionAdmitResult, error)
	// ClaimHeadSessionRun claims the earliest queued run. An unexpired lease
	// returns (nil, nil). An expired lease is marked interrupted, never succeeded.
	ClaimHeadSessionRun(userID, sessionID, workerID string) (*model.SessionRun, error)
	// HeartbeatSessionRun extends the lease. A stale fence returns ErrSessionRunFence.
	HeartbeatSessionRun(userID, sessionID, runID, workerID string, fence int64) error
	// FinalizeSessionRun commits a terminal status only for the current fence.
	FinalizeSessionRun(userID, sessionID, runID string, fence int64, status, errText string) error
	// SnapshotSessionExecution reads the session projection from run rows.
	SnapshotSessionExecution(userID, sessionID string) (model.SessionExecutionSnapshot, error)
	// GetSessionRun returns one admitted run, or (nil, nil) when it does not exist.
	GetSessionRun(userID, sessionID, runID string) (*model.SessionRun, error)
	// FindSessionRun reads an admission receipt without enqueueing a new turn.
	FindSessionRun(userID, sessionID, idempotencyKey string) (*model.SessionRun, error)

	// --- Visited-node tracking (user-scoped, in-memory, not persisted) ---

	AddVisitedNode(userID string, nodeDigest *model.NodeDigest)
	GetVisitedNodes(userID string) map[string]*model.NodeDigest
	GetVisitedNodePaths(userID string) []string
	HasVisitedNode(userID string, nodePath string) bool
	ClearVisitedNodes(userID string)

	// --- Lifecycle & introspection ---

	// Close releases backend resources (DB handle / client connection).
	Close() error
	// BackendInfo describes the backend for diagnostics and the debug dashboard.
	BackendInfo() debuger.BackendInfo
}

// Compile-time guarantee that every backend implements the full Store contract.
// If a backend ever drifts (a missing or mis-typed method), the build fails here
// instead of surfacing as a runtime type-assertion failure.
var (
	_ Store = (*SQLiteStore)(nil)
	_ Store = (*MongoDBStore)(nil)
	_ Store = (*PostgreSQLStore)(nil)
	_ Store = (*DBStore)(nil)
)

// Config selects and configures a storage backend for Open.
type Config struct {
	// Backend is "postgres" (production), "sqlite" (tests / library default),
	// or "mongodb" (secondary). Empty Backend opens SQLite.
	Backend string
	// SQLitePath is the SQLite database file path. Empty defaults to
	// "./data/sessions.db"; use ":memory:" for an ephemeral in-memory store.
	SQLitePath string
	// MongoURI is the MongoDB connection URI (required for the mongodb backend).
	MongoURI string
	// MongoDatabase overrides the MongoDB database name (default "agentize").
	MongoDatabase string
	// MongoOpTimeout overrides the per-operation timeout for the mongodb
	// backend (default 12s).
	MongoOpTimeout time.Duration
	// PostgreSQL uses an isolated schema (default "agentize") and its own
	// bounded pool on the host application's configured PostgreSQL server.
	PostgresAddr           string
	PostgresDatabase       string
	PostgresUser           string
	PostgresPassword       string
	PostgresSSLMode        string
	PostgresSchema         string
	PostgresConnectTimeout time.Duration
	PostgresMaxOpenConns   int
	PostgresMaxIdleConns   int
	// Quotas bounds per-user/per-session storage growth (zero values =
	// unlimited). Enforced on every backend with ErrQuotaExceeded.
	Quotas Quotas
}

// Open creates a Store for the configured backend. It is the single entry point
// an application should use so that switching databases is a one-line config
// change rather than a code change.
//
// Production hosts must set Backend to "postgres". An empty backend still
// opens SQLite so isolated unit tests and the library default keep working.
func Open(cfg Config) (Store, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Backend)) {
	case "", "sqlite":
		path := cfg.SQLitePath
		if path == "" {
			path = "./data/sessions.db"
		}
		s, err := NewDBStoreWithPath(path)
		if err != nil {
			return nil, err
		}
		s.SetQuotas(cfg.Quotas)
		return s, nil
	case "mongodb", "mongo":
		if cfg.MongoURI == "" {
			return nil, fmt.Errorf("store: MongoURI is required for the mongodb backend")
		}
		mcfg := DefaultMongoDBStoreConfig()
		mcfg.URI = cfg.MongoURI
		if cfg.MongoDatabase != "" {
			mcfg.Database = cfg.MongoDatabase
		}
		if cfg.MongoOpTimeout > 0 {
			mcfg.OpTimeout = cfg.MongoOpTimeout
		}
		s, err := NewMongoDBStore(mcfg)
		if err != nil {
			return nil, err
		}
		s.SetQuotas(cfg.Quotas)
		return s, nil
	case "postgres", "postgresql":
		if strings.TrimSpace(cfg.PostgresAddr) == "" || strings.TrimSpace(cfg.PostgresDatabase) == "" {
			return nil, fmt.Errorf("store: PostgresAddr and PostgresDatabase are required for the postgres backend")
		}
		pcfg := DefaultPostgreSQLStoreConfig()
		pcfg.Addr = cfg.PostgresAddr
		pcfg.Database = cfg.PostgresDatabase
		pcfg.User = cfg.PostgresUser
		pcfg.Password = cfg.PostgresPassword
		pcfg.SSLMode = cfg.PostgresSSLMode
		pcfg.Schema = cfg.PostgresSchema
		pcfg.ConnectTimeout = cfg.PostgresConnectTimeout
		pcfg.MaxOpenConns = cfg.PostgresMaxOpenConns
		pcfg.MaxIdleConns = cfg.PostgresMaxIdleConns
		s, err := NewPostgreSQLStore(pcfg)
		if err != nil {
			return nil, err
		}
		s.SetQuotas(cfg.Quotas)
		return s, nil
	default:
		return nil, fmt.Errorf("store: unknown backend %q (want \"sqlite\", \"mongodb\", or \"postgres\")", cfg.Backend)
	}
}

// sortOpenedFilesByOpenedAtAsc orders opened files oldest-first, the ordering
// the SQLite backend produces via "ORDER BY opened_at ASC". Both backends sort
// identically so callers see the same order regardless of database.
func sortOpenedFilesByOpenedAtAsc(files []*model.OpenedFile) {
	sort.SliceStable(files, func(i, j int) bool {
		return files[i].OpenedAt.Before(files[j].OpenedAt)
	})
}

// sqlitePathLabel makes a SQLite path human-friendly for display.
func sqlitePathLabel(path string) string {
	if path == "" || path == ":memory:" {
		return "in-memory"
	}
	return path
}

// redactURI strips any "user:pass@" credentials from a connection URI so the
// backend's location can be displayed without leaking secrets. It isolates the
// authority (between "://" and the first "/") and replaces userinfo with "***".
func redactURI(uri string) string {
	if uri == "" {
		return ""
	}
	i := strings.Index(uri, "://")
	if i < 0 {
		return uri
	}
	scheme := uri[:i+3]
	rest := uri[i+3:]
	authority := rest
	tail := ""
	if slash := strings.Index(rest, "/"); slash >= 0 {
		authority = rest[:slash]
		tail = rest[slash:]
	}
	if at := strings.Index(authority, "@"); at >= 0 {
		authority = "***@" + authority[at+1:]
	}
	return scheme + authority + tail
}
