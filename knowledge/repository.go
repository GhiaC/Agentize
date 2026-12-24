package knowledge

import (
	"context"
	"fmt"

	"sort"
	"strings"

	"github.com/ghiac/agentize/fsrepo"
	"github.com/ghiac/agentize/model"
)

var _ fsrepo.Repository = (*Repository)(nil)

// Repository exposes the effective, read-only knowledge state produced by the
// single mutation worker. It never writes baseline files or event storage.
type Repository struct {
	worker *Worker
}

func NewRepository(worker *Worker) (*Repository, error) {
	if worker == nil {
		return nil, fmt.Errorf("knowledge worker is required")
	}
	return &Repository{worker: worker}, nil
}

func (r *Repository) CanonicalPath(nodePath string) (string, error) {
	return normalizePath(nodePath)
}

func (r *Repository) LoadNode(nodePath string) (*model.Node, error) {
	return r.load(nodePath)
}

func (r *Repository) LoadNodeFresh(nodePath string) (*model.Node, error) {
	return r.load(nodePath)
}

func (r *Repository) GetChildren(nodePath string) ([]string, error) {
	state := r.worker.State()
	canonical, err := normalizePath(nodePath)
	if err != nil {
		return nil, err
	}
	prefix := canonical + "/"
	children := make(map[string]struct{})
	for candidate := range state.Nodes {
		if !strings.HasPrefix(candidate, prefix) {
			continue
		}
		rest := strings.TrimPrefix(candidate, prefix)
		name := strings.SplitN(rest, "/", 2)[0]
		children[canonical+"/"+name] = struct{}{}
	}
	result := make([]string, 0, len(children))
	for child := range children {
		result = append(result, child)
	}
	sort.Strings(result)
	return result, nil
}

func (r *Repository) HasNext(nodePath string) bool {
	children, err := r.GetChildren(nodePath)
	return err == nil && len(children) > 0
}

func (r *Repository) NextPath(nodePath string) (string, bool) {
	children, err := r.GetChildren(nodePath)
	if err != nil || len(children) == 0 {
		return "", false
	}
	return children[0], true
}

func (r *Repository) InvalidateCache(string) {}

func (r *Repository) SetSummaryGenerator(fsrepo.SummaryGenerator) {}

func (r *Repository) EnsureSummaries(context.Context, bool) error { return nil }

func (r *Repository) load(nodePath string) (*model.Node, error) {
	canonical, err := normalizePath(nodePath)
	if err != nil {
		return nil, err
	}
	node, ok := r.worker.State().Nodes[canonical]
	if !ok {
		return nil, fmt.Errorf("knowledge node does not exist: %s", canonical)
	}
	return &model.Node{Path: node.Path, ID: node.ID, Title: node.Title, Description: node.Description, Summary: node.Summary, Content: node.Content, Auth: node.Auth, Tools: append([]model.Tool(nil), node.Tools...)}, nil
}
