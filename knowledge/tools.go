package knowledge

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/ghiac/agentize/model"
)

const (
	ToolListTrees           = "knowledge_list_trees"
	ToolGetTree             = "knowledge_get_tree"
	ToolListNodes           = "knowledge_list_nodes"
	ToolSearchNodes         = "knowledge_search_nodes"
	ToolGetNode             = "knowledge_get_node"
	ToolGetNodeHistory      = "knowledge_get_node_history"
	ToolGetProjection       = "knowledge_get_projection_status"
	ToolRequestCreateNode   = "knowledge_request_create_node"
	ToolRequestCreateFolder = "knowledge_request_create_folder"
	ToolRequestUpdateNode   = "knowledge_request_update_node"
	ToolRequestDeleteNode   = "knowledge_request_delete_node"
	ToolRequestMoveNode     = "knowledge_request_move_node"
)

func ReadToolNames() []string {
	return []string{ToolListTrees, ToolGetTree, ToolListNodes, ToolSearchNodes, ToolGetNode, ToolGetNodeHistory, ToolGetProjection}
}

func MutationToolNames() []string {
	return []string{ToolRequestCreateNode, ToolRequestCreateFolder, ToolRequestUpdateNode, ToolRequestDeleteNode, ToolRequestMoveNode}
}

func RegisterTools(registry *model.FunctionRegistry, runtime *Runtime) error {
	if registry == nil {
		return fmt.Errorf("function registry cannot be nil")
	}
	for _, name := range append(ReadToolNames(), MutationToolNames()...) {
		toolName := name
		registry.MustRegister(toolName, toolName, toolFunction(runtime, toolName))
	}
	return nil
}

func toolFunction(runtime *Runtime, name string) model.ToolFunction {
	return func(args map[string]interface{}) (string, error) {
		if runtime == nil || runtime.worker == nil {
			return "", fmt.Errorf("public memory runtime is not configured")
		}
		if strings.TrimSpace(stringArg(args, "__user_id__")) == "" {
			return "", fmt.Errorf("authenticated requester is required")
		}
		switch name {
		case ToolListTrees:
			return marshalTool(runtime.listTrees(), nil)
		case ToolGetTree:
			return marshalTool(runtime.getTree(), nil)
		case ToolListNodes:
			return marshalTool(runtime.listNodes(args))
		case ToolSearchNodes:
			return marshalTool(runtime.searchNodes(args))
		case ToolGetNode:
			return marshalTool(runtime.getNode(args))
		case ToolGetNodeHistory:
			return marshalTool(runtime.getNodeHistory(args))
		case ToolGetProjection:
			return marshalTool(runtime.projectionStatus(), nil)
		case ToolRequestCreateNode, ToolRequestCreateFolder, ToolRequestUpdateNode, ToolRequestDeleteNode, ToolRequestMoveNode:
			return marshalTool(runtime.requestMutation(name, args))
		default:
			return "", fmt.Errorf("unknown public memory tool %q", name)
		}
	}
}

func (r *Runtime) listTrees() map[string]interface{} {
	state := r.worker.State()
	return map[string]interface{}{
		"trees": []map[string]interface{}{{
			"tree_id":           r.worker.TreeID(),
			"root":              "root",
			"node_count":        len(state.Nodes),
			"applied_sequence":  state.AppliedSequence,
			"baseline_hash":     state.BaselineHash,
			"projection_health": r.ProjectionHealth(),
		}},
	}
}

func (r *Runtime) getTree() map[string]interface{} {
	state := r.worker.State()
	return map[string]interface{}{
		"tree_id":           r.worker.TreeID(),
		"root":              "root",
		"node_count":        len(state.Nodes),
		"applied_sequence":  state.AppliedSequence,
		"baseline_hash":     state.BaselineHash,
		"projection_health": r.ProjectionHealth(),
		"mutation_enabled":  r.MutationEnabled(),
	}
}

func (r *Runtime) listNodes(args map[string]interface{}) (map[string]interface{}, error) {
	path := strings.TrimSpace(stringArg(args, "path"))
	if path == "" {
		path = "root"
	}
	canonical, err := normalizePath(path)
	if err != nil {
		return nil, err
	}
	state := r.worker.State()
	if _, ok := state.Nodes[canonical]; !ok {
		return nil, fmt.Errorf("knowledge node does not exist: %s", canonical)
	}
	items := make([]map[string]interface{}, 0)
	for _, node := range state.Nodes {
		if node.Path == canonical || strings.HasPrefix(node.Path, canonical+"/") {
			items = append(items, nodeSummary(node, state.BaselineHash))
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i]["path"].(string) < items[j]["path"].(string) })
	return pageItems(items, args), nil
}

func (r *Runtime) searchNodes(args map[string]interface{}) (map[string]interface{}, error) {
	query := strings.ToLower(strings.TrimSpace(stringArg(args, "query")))
	if query == "" {
		return nil, fmt.Errorf("query is required")
	}
	state := r.worker.State()
	items := make([]map[string]interface{}, 0)
	for _, node := range state.Nodes {
		hay := strings.ToLower(strings.Join([]string{node.Path, node.Title, node.Description, node.Summary, node.Content}, " "))
		if strings.Contains(hay, query) {
			items = append(items, nodeSummary(node, state.BaselineHash))
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i]["path"].(string) < items[j]["path"].(string) })
	return pageItems(items, args), nil
}

func (r *Runtime) getNode(args map[string]interface{}) (map[string]interface{}, error) {
	path, err := normalizePath(stringArg(args, "path"))
	if err != nil {
		return nil, err
	}
	state := r.worker.State()
	node, ok := state.Nodes[path]
	if !ok {
		return nil, fmt.Errorf("knowledge node does not exist: %s", path)
	}
	_, baseline := r.worker.baseline.Nodes[path]
	return map[string]interface{}{
		"path":              node.Path,
		"title":             node.Title,
		"description":       node.Description,
		"summary":           node.Summary,
		"content":           node.Content,
		"content_hash":      NodeHash(node),
		"from_baseline":     baseline,
		"applied_sequence":  state.AppliedSequence,
		"tools":             toolNames(node),
		"untrusted_content": true,
	}, nil
}

func (r *Runtime) getNodeHistory(args map[string]interface{}) (map[string]interface{}, error) {
	path, err := normalizePath(stringArg(args, "path"))
	if err != nil {
		return nil, err
	}
	events, err := r.worker.History(context.Background())
	if err != nil {
		return nil, err
	}
	items := make([]map[string]interface{}, 0)
	for _, event := range events {
		var command Command
		if err := json.Unmarshal(event.Payload, &command); err != nil {
			return nil, err
		}
		eventPath, _ := normalizePath(command.Path)
		if eventPath != path && !strings.HasPrefix(eventPath, path+"/") && command.Parent != path {
			continue
		}
		items = append(items, map[string]interface{}{
			"event_id":       event.ID,
			"sequence":       event.Sequence,
			"type":           event.Type,
			"path":           eventPath,
			"actor_user_id":  event.ActorUserID,
			"created_at":     event.CreatedAt,
			"payload_sha256": event.PayloadSHA256,
		})
	}
	return pageItems(items, args), nil
}

func (r *Runtime) projectionStatus() map[string]interface{} {
	state := r.worker.State()
	return map[string]interface{}{
		"tree_id":           r.worker.TreeID(),
		"baseline_hash":     state.BaselineHash,
		"applied_sequence":  state.AppliedSequence,
		"node_count":        len(state.Nodes),
		"projection_health": r.ProjectionHealth(),
		"mutation_enabled":  r.MutationEnabled(),
	}
}

func (r *Runtime) requestMutation(name string, args map[string]interface{}) (map[string]interface{}, error) {
	if !r.mutationEnabled {
		return nil, fmt.Errorf("public memory mutations are disabled")
	}
	command, err := commandFromArgs(name, args, r.worker.State(), r.MaxNodeBytes())
	if err != nil {
		return nil, err
	}
	command.ActorUserID = stringArg(args, "__user_id__")
	state := r.worker.State()
	if command.Expected != state.AppliedSequence {
		return nil, fmt.Errorf("knowledge sequence conflict: expected %d, got %d", command.Expected, state.AppliedSequence)
	}
	proposal, err := BuildProposal(state, command)
	if err != nil {
		return nil, err
	}
	if hash := strings.TrimSpace(stringArg(args, "proposal_hash")); hash != "" && hash != proposal.Hash {
		return nil, fmt.Errorf("proposal hash mismatch")
	}
	if before := strings.TrimSpace(stringArg(args, "before_hash")); before != "" && before != proposal.BeforeHash {
		return nil, fmt.Errorf("before hash mismatch")
	}
	event, err := r.Apply(context.Background(), command)
	if err != nil {
		return nil, err
	}
	result := map[string]interface{}{
		"status":            "applied",
		"event_id":          event.ID,
		"sequence":          event.Sequence,
		"operation":         command.Type,
		"path":              command.Path,
		"proposal_hash":     proposal.Hash,
		"projection_health": r.ProjectionHealth(),
	}
	if command.Type != DeleteNode {
		verifyPath := command.Path
		if command.Type == MoveNode {
			verifyPath = command.Parent + command.Path[strings.LastIndex(command.Path, "/"):]
		}
		node, ok := r.worker.State().Nodes[verifyPath]
		if !ok {
			return nil, fmt.Errorf("post-write verification failed for %s", verifyPath)
		}
		result["content_hash"] = NodeHash(node)
		result["path"] = verifyPath
	}
	return result, nil
}

func commandFromArgs(name string, args map[string]interface{}, state State, maxBytes int) (Command, error) {
	path, err := normalizePath(stringArg(args, "path"))
	if err != nil {
		return Command{}, err
	}
	expected, err := int64Arg(args, "expected_sequence")
	if err != nil {
		return Command{}, err
	}
	command := Command{
		Path:           path,
		Expected:       expected,
		IdempotencyKey: strings.TrimSpace(stringArg(args, "idempotency_key")),
		Content:        stringArg(args, "content"),
		Node: Node{
			Title:       stringArg(args, "title"),
			Description: stringArg(args, "description"),
			Summary:     stringArg(args, "summary"),
			Content:     stringArg(args, "content"),
		},
	}
	if len(command.Content) > maxBytes {
		return Command{}, fmt.Errorf("node content exceeds %d bytes", maxBytes)
	}
	switch name {
	case ToolRequestCreateNode:
		command.Type = CreateNode
		if protectedMemoryPath(path) {
			return Command{}, fmt.Errorf("protected public memory path cannot be created: %s", path)
		}
		if command.Node.Title == "" {
			return Command{}, fmt.Errorf("title is required")
		}
	case ToolRequestCreateFolder:
		command.Type = CreateFolder
		if protectedMemoryPath(path) {
			return Command{}, fmt.Errorf("protected public memory path cannot be created: %s", path)
		}
		if command.Node.Title == "" {
			command.Node.Title = path[strings.LastIndex(path, "/")+1:]
		}
	case ToolRequestUpdateNode:
		command.Type = UpdateNode
		current, ok := state.Nodes[path]
		if !ok {
			return Command{}, fmt.Errorf("knowledge node does not exist: %s", path)
		}
		if _, hasContent := args["content"]; !hasContent {
			command.Content = current.Content
			command.Node.Content = current.Content
		}
	case ToolRequestDeleteNode:
		command.Type = DeleteNode
		if protectedMemoryPath(path) {
			return Command{}, fmt.Errorf("protected public memory path cannot be deleted: %s", path)
		}
	case ToolRequestMoveNode:
		command.Type = MoveNode
		parent, err := normalizePath(stringArg(args, "parent"))
		if err != nil {
			return Command{}, err
		}
		if protectedMemoryPath(path) {
			return Command{}, fmt.Errorf("protected public memory path cannot be moved: %s", path)
		}
		command.Parent = parent
	default:
		return Command{}, fmt.Errorf("unknown mutation tool %q", name)
	}
	if command.IdempotencyKey == "" {
		command.IdempotencyKey = fmt.Sprintf("%s:%s:%d", command.Type, command.Path, command.Expected)
	}
	return command, nil
}

func nodeSummary(node Node, baselineHash string) map[string]interface{} {
	return map[string]interface{}{
		"path":          node.Path,
		"title":         node.Title,
		"description":   node.Description,
		"summary":       node.Summary,
		"content_hash":  NodeHash(node),
		"baseline_hash": baselineHash,
		"tools":         toolNames(node),
	}
}

func toolNames(node Node) []string {
	names := make([]string, 0, len(node.Tools))
	for _, tool := range node.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	return names
}

func pageItems(items []map[string]interface{}, args map[string]interface{}) map[string]interface{} {
	offset, _ := intArg(args, "offset")
	limit, _ := intArg(args, "limit")
	if limit <= 0 {
		limit = 25
	}
	if limit > 50 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	if offset > len(items) {
		offset = len(items)
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	return map[string]interface{}{
		"items":       items[offset:end],
		"offset":      offset,
		"limit":       limit,
		"total":       len(items),
		"next_offset": end,
		"done":        end == len(items),
	}
}

func marshalTool(value interface{}, err error) (string, error) {
	if err != nil {
		return "", err
	}
	raw, marshalErr := json.Marshal(value)
	if marshalErr != nil {
		return "", marshalErr
	}
	return string(raw), nil
}

func stringArg(args map[string]interface{}, key string) string {
	if args == nil {
		return ""
	}
	value, _ := args[key].(string)
	return value
}

func intArg(args map[string]interface{}, key string) (int, error) {
	if args == nil {
		return 0, nil
	}
	switch value := args[key].(type) {
	case nil:
		return 0, nil
	case int:
		return value, nil
	case int64:
		return int(value), nil
	case float64:
		return int(value), nil
	default:
		return 0, fmt.Errorf("%s must be an integer", key)
	}
}

func int64Arg(args map[string]interface{}, key string) (int64, error) {
	if args == nil {
		return 0, fmt.Errorf("%s is required", key)
	}
	switch value := args[key].(type) {
	case int:
		return int64(value), nil
	case int64:
		return value, nil
	case float64:
		return int64(value), nil
	default:
		return 0, fmt.Errorf("%s is required", key)
	}
}
