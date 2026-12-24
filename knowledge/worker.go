package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ghiac/agentize/model"
)

const eventSchemaVersion = 1

type Node struct {
	Path        string
	ID          string
	Title       string
	Description string
	Summary     string
	Content     string
	Auth        model.Auth
	Tools       []model.Tool
}

type State struct {
	Nodes           map[string]Node
	BaselineHash    string
	AppliedSequence int64
}

type Event struct {
	ID             string          `json:"id"`
	TreeID         string          `json:"tree_id"`
	Sequence       int64           `json:"sequence"`
	Type           string          `json:"type"`
	SchemaVersion  int             `json:"schema_version"`
	Payload        json.RawMessage `json:"payload"`
	PayloadSHA256  string          `json:"payload_sha256"`
	IdempotencyKey string          `json:"idempotency_key"`
	ActorUserID    string          `json:"actor_user_id"`
	CreatedAt      time.Time       `json:"created_at"`
}

type EventStore interface {
	Append(context.Context, Event, int64) (Event, error)
	List(context.Context, string) ([]Event, error)
}

type idempotencyLookup interface {
	FindByIdempotency(treeID, key string) (Event, bool)
}

type MemoryEventStore struct {
	mu     sync.Mutex
	events map[string][]Event
	keys   map[string]Event
}

func NewMemoryEventStore() *MemoryEventStore {
	return &MemoryEventStore{events: make(map[string][]Event), keys: make(map[string]Event)}
}

func (s *MemoryEventStore) Append(_ context.Context, event Event, expected int64) (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := s.events[event.TreeID]
	current := int64(len(items))
	if current != expected {
		return Event{}, fmt.Errorf("knowledge sequence conflict: expected %d, got %d", expected, current)
	}
	if event.IdempotencyKey != "" {
		if previous, ok := s.keys[event.TreeID+"\x00"+event.IdempotencyKey]; ok {
			return previous, nil
		}
	}
	event.Sequence = current + 1
	items = append(items, event)
	s.events[event.TreeID] = items
	if event.IdempotencyKey != "" {
		s.keys[event.TreeID+"\x00"+event.IdempotencyKey] = event
	}
	return event, nil
}

func (s *MemoryEventStore) List(_ context.Context, treeID string) ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := append([]Event(nil), s.events[treeID]...)
	return items, nil
}

func (s *MemoryEventStore) FindByIdempotency(treeID, key string) (Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	event, ok := s.keys[treeID+"\x00"+key]
	return event, ok
}

type Command struct {
	Type           string
	Path           string
	Parent         string
	Node           Node
	Content        string
	Expected       int64
	IdempotencyKey string
	ActorUserID    string
}

const (
	CreateTree   = "tree_created"
	CreateNode   = "node_created"
	CreateFolder = "folder_created"
	UpdateNode   = "node_updated"
	DeleteNode   = "node_deleted"
	MoveNode     = "node_moved"
)

type Worker struct {
	mu       sync.Mutex
	treeID   string
	baseline State
	state    map[string]Node
	sequence int64
	store    EventStore
}

func NewWorker(treeID string, baseline State, store EventStore) (*Worker, error) {
	if strings.TrimSpace(treeID) == "" {
		return nil, fmt.Errorf("tree id is required")
	}
	if store == nil {
		return nil, fmt.Errorf("event store is required")
	}
	base := cloneNodes(baseline.Nodes)
	return &Worker{treeID: treeID, baseline: State{Nodes: base, BaselineHash: baselineHash(base)}, state: cloneNodes(base), store: store}, nil
}

func (w *Worker) TreeID() string {
	if w == nil {
		return ""
	}
	return w.treeID
}

func (w *Worker) State() State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return State{Nodes: cloneNodes(w.state), BaselineHash: w.baseline.BaselineHash, AppliedSequence: w.sequence}
}

func (w *Worker) History(ctx context.Context) ([]Event, error) {
	if w == nil || w.store == nil {
		return nil, fmt.Errorf("event store is required")
	}
	return w.store.List(ctx, w.treeID)
}

func (w *Worker) Replay(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	events, err := w.store.List(ctx, w.treeID)
	if err != nil {
		return err
	}
	state := cloneNodes(w.baseline.Nodes)
	var sequence int64
	for _, event := range events {
		if event.Sequence != sequence+1 {
			return fmt.Errorf("knowledge event sequence gap: expected %d, got %d", sequence+1, event.Sequence)
		}
		if err := applyEvent(state, event); err != nil {
			return err
		}
		sequence = event.Sequence
	}
	w.state, w.sequence = state, sequence
	return nil
}

func (w *Worker) Apply(ctx context.Context, command Command) (Event, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if command.IdempotencyKey != "" {
		if lookup, ok := w.store.(idempotencyLookup); ok {
			if event, found := lookup.FindByIdempotency(w.treeID, command.IdempotencyKey); found {
				return event, nil
			}
		}
	}
	if command.Expected != w.sequence {
		return Event{}, fmt.Errorf("knowledge sequence conflict: expected %d, got %d", command.Expected, w.sequence)
	}
	if err := validateCommand(command, w.state); err != nil {
		return Event{}, err
	}
	payload, err := json.Marshal(command)
	if err != nil {
		return Event{}, err
	}
	event := Event{ID: fmt.Sprintf("%s-%d", w.treeID, time.Now().UnixNano()), TreeID: w.treeID, Type: command.Type, SchemaVersion: eventSchemaVersion, Payload: payload, PayloadSHA256: hashBytes(payload), IdempotencyKey: command.IdempotencyKey, ActorUserID: command.ActorUserID, CreatedAt: time.Now().UTC()}
	stored, err := w.store.Append(ctx, event, w.sequence)
	if err != nil {
		return Event{}, err
	}
	if stored.Sequence <= w.sequence {
		return stored, nil
	}
	if err := applyEvent(w.state, stored); err != nil {
		return Event{}, err
	}
	w.sequence = stored.Sequence
	return stored, nil
}

func validateCommand(command Command, nodes map[string]Node) error {
	p, err := normalizePath(command.Path)
	if err != nil {
		return err
	}
	switch command.Type {
	case CreateTree, CreateFolder, CreateNode:
		if _, exists := nodes[p]; exists {
			return fmt.Errorf("knowledge node already exists: %s", p)
		}
		parent := path.Dir(p)
		if p == "root" {
			return fmt.Errorf("root cannot be created by an event")
		}
		if _, exists := nodes[parent]; !exists {
			return fmt.Errorf("knowledge parent does not exist: %s", parent)
		}
	case UpdateNode, DeleteNode, MoveNode:
		if _, exists := nodes[p]; !exists {
			return fmt.Errorf("knowledge node does not exist: %s", p)
		}
	default:
		return fmt.Errorf("unknown knowledge event type: %s", command.Type)
	}
	if command.Type == MoveNode {
		if _, err := normalizePath(command.Parent); err != nil {
			return err
		}
		if _, exists := nodes[command.Parent]; !exists {
			return fmt.Errorf("knowledge destination does not exist: %s", command.Parent)
		}
		if command.Parent == p || strings.HasPrefix(command.Parent, p+"/") {
			return fmt.Errorf("knowledge node cannot move into itself")
		}
	}
	return nil
}

func applyEvent(nodes map[string]Node, event Event) error {
	if hashBytes(event.Payload) != event.PayloadSHA256 {
		return fmt.Errorf("knowledge event payload checksum mismatch: %s", event.ID)
	}
	var command Command
	if err := json.Unmarshal(event.Payload, &command); err != nil {
		return err
	}
	p, err := normalizePath(command.Path)
	if err != nil {
		return err
	}
	switch event.Type {
	case CreateTree, CreateFolder, CreateNode:
		command.Node.Path = p
		if command.Node.ID == "" {
			command.Node.ID = p
		}
		nodes[p] = command.Node
	case UpdateNode:
		node := nodes[p]
		if command.Node.Title != "" {
			node.Title = command.Node.Title
		}
		if command.Node.Description != "" {
			node.Description = command.Node.Description
		}
		if command.Node.Summary != "" {
			node.Summary = command.Node.Summary
		}
		node.Content = command.Content
		nodes[p] = node
	case DeleteNode:
		for candidate := range nodes {
			if candidate == p || strings.HasPrefix(candidate, p+"/") {
				delete(nodes, candidate)
			}
		}
	case MoveNode:
		destination, _ := normalizePath(command.Parent)
		moved := make(map[string]Node)
		for candidate, node := range nodes {
			if candidate != p && !strings.HasPrefix(candidate, p+"/") {
				continue
			}
			relative := strings.TrimPrefix(candidate, p)
			newPath := destination + relative
			node.Path = newPath
			moved[newPath] = node
			delete(nodes, candidate)
		}
		for candidate, node := range moved {
			nodes[candidate] = node
		}
	default:
		return fmt.Errorf("unknown knowledge event type: %s", event.Type)
	}
	return nil
}

func normalizePath(value string) (string, error) {
	if strings.TrimSpace(value) == "" || strings.Contains(value, "\\") || strings.HasPrefix(value, "/") {
		return "", fmt.Errorf("invalid knowledge path")
	}
	cleaned := path.Clean(value)
	if cleaned != "root" && !strings.HasPrefix(cleaned, "root/") {
		return "", fmt.Errorf("knowledge path must stay under root")
	}
	if cleaned == "." || strings.Contains(cleaned, "..") {
		return "", fmt.Errorf("invalid knowledge path")
	}
	return cleaned, nil
}

func cloneNodes(nodes map[string]Node) map[string]Node {
	copyNodes := make(map[string]Node, len(nodes))
	for key, node := range nodes {
		node.Tools = append([]model.Tool(nil), node.Tools...)
		copyNodes[key] = node
	}
	return copyNodes
}

func baselineHash(nodes map[string]Node) string {
	keys := make([]string, 0, len(nodes))
	for key := range nodes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, key := range keys {
		node := nodes[key]
		builder.WriteString(key)
		builder.WriteByte(0)
		builder.WriteString(node.Content)
		builder.WriteByte(0)
	}
	return hashBytes([]byte(builder.String()))
}

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
