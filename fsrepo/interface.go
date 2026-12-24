package fsrepo

import "context"
import "github.com/ghiac/agentize/model"

// Repository is the read-only knowledge repository contract consumed by the
// engine. Implementations may load nodes from files, an overlay, or another
// immutable source; mutation and persistence belong outside this interface.
type Repository interface {
	LoadNode(path string) (*model.Node, error)
	LoadNodeFresh(path string) (*model.Node, error)
	CanonicalPath(path string) (string, error)
	GetChildren(path string) ([]string, error)
	HasNext(path string) bool
	NextPath(path string) (string, bool)
	InvalidateCache(path string)
	SetSummaryGenerator(SummaryGenerator)
	EnsureSummaries(context.Context, bool) error
}

var _ Repository = (*NodeRepository)(nil)
