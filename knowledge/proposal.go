package knowledge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const AdminNodePath = "root/knowledge_admin"

type Proposal struct {
	Operation        string `json:"operation"`
	Path             string `json:"path"`
	Parent           string `json:"parent,omitempty"`
	Title            string `json:"title,omitempty"`
	Description      string `json:"description,omitempty"`
	Summary          string `json:"summary,omitempty"`
	Content          string `json:"content,omitempty"`
	ExpectedSequence int64  `json:"expected_sequence"`
	BeforeHash       string `json:"before_hash"`
	AfterHash        string `json:"after_hash"`
	Hash             string `json:"hash"`
}

func NodeHash(node Node) string {
	payload, _ := json.Marshal(struct {
		Path        string `json:"path"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Summary     string `json:"summary"`
		Content     string `json:"content"`
	}{node.Path, node.Title, node.Description, node.Summary, node.Content})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func (p Proposal) canonicalHash() string {
	clone := p
	clone.Hash = ""
	payload, _ := json.Marshal(clone)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func BuildProposal(state State, command Command) (Proposal, error) {
	path, err := normalizePath(command.Path)
	if err != nil {
		return Proposal{}, err
	}
	proposal := Proposal{
		Operation:        command.Type,
		Path:             path,
		Parent:           command.Parent,
		Title:            command.Node.Title,
		Description:      command.Node.Description,
		Summary:          command.Node.Summary,
		Content:          command.Content,
		ExpectedSequence: command.Expected,
	}
	if command.Type == UpdateNode && proposal.Content == "" {
		proposal.Content = command.Node.Content
	}
	if current, ok := state.Nodes[path]; ok {
		proposal.BeforeHash = NodeHash(current)
	}
	switch command.Type {
	case CreateNode, CreateFolder, CreateTree:
		after := command.Node
		after.Path = path
		if after.Content == "" {
			after.Content = command.Content
		}
		proposal.AfterHash = NodeHash(after)
	case UpdateNode:
		after := state.Nodes[path]
		if command.Node.Title != "" {
			after.Title = command.Node.Title
		}
		if command.Node.Description != "" {
			after.Description = command.Node.Description
		}
		if command.Node.Summary != "" {
			after.Summary = command.Node.Summary
		}
		after.Content = command.Content
		proposal.AfterHash = NodeHash(after)
	case DeleteNode:
		proposal.AfterHash = ""
	case MoveNode:
		parent, err := normalizePath(command.Parent)
		if err != nil {
			return Proposal{}, err
		}
		proposal.Parent = parent
		after := state.Nodes[path]
		if idx := strings.LastIndex(path, "/"); idx >= 0 {
			after.Path = parent + path[idx:]
		}
		proposal.AfterHash = NodeHash(after)
	default:
		return Proposal{}, fmt.Errorf("unknown knowledge event type: %s", command.Type)
	}
	proposal.Hash = proposal.canonicalHash()
	return proposal, nil
}

func protectedMemoryPath(path string) bool {
	return path == "root" || path == AdminNodePath || strings.HasPrefix(path, AdminNodePath+"/")
}
