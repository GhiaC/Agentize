package knowledge

import (
	"context"
	"fmt"
	"sync"
)

const defaultMaxNodeBytes = 262144

// Reloader publishes a newly applied knowledge projection to the host engine.
type Reloader interface {
	Reload() error
}

// Runtime owns the single mutation worker, effective repository and reload hook.
type Runtime struct {
	mu               sync.Mutex
	worker           *Worker
	repo             *Repository
	store            EventStore
	reloader         Reloader
	mutationEnabled  bool
	maxNodeBytes     int
	projectionHealth string
}

type RuntimeOptions struct {
	TreeID          string
	BaselinePath    string
	Store           EventStore
	MutationEnabled bool
	MaxNodeBytes    int
}

func OpenRuntime(opts RuntimeOptions) (*Runtime, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("event store is required")
	}
	baseline, err := LoadBaseline(opts.BaselinePath)
	if err != nil {
		return nil, err
	}
	worker, err := NewWorker(opts.TreeID, baseline, opts.Store)
	if err != nil {
		return nil, err
	}
	if err := worker.Replay(context.Background()); err != nil {
		return nil, err
	}
	repo, err := NewRepository(worker)
	if err != nil {
		return nil, err
	}
	maxBytes := opts.MaxNodeBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxNodeBytes
	}
	return &Runtime{
		worker:           worker,
		repo:             repo,
		store:            opts.Store,
		mutationEnabled:  opts.MutationEnabled,
		maxNodeBytes:     maxBytes,
		projectionHealth: "ok",
	}, nil
}

func (r *Runtime) Worker() *Worker {
	if r == nil {
		return nil
	}
	return r.worker
}

func (r *Runtime) Repository() *Repository {
	if r == nil {
		return nil
	}
	return r.repo
}

func (r *Runtime) MutationEnabled() bool {
	return r != nil && r.mutationEnabled
}

func (r *Runtime) MaxNodeBytes() int {
	if r == nil || r.maxNodeBytes <= 0 {
		return defaultMaxNodeBytes
	}
	return r.maxNodeBytes
}

func (r *Runtime) ProjectionHealth() string {
	if r == nil {
		return "unavailable"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.projectionHealth
}

func (r *Runtime) SetReloader(reloader Reloader) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.reloader = reloader
	r.mu.Unlock()
}

func (r *Runtime) Apply(ctx context.Context, command Command) (Event, error) {
	if r == nil || r.worker == nil {
		return Event{}, fmt.Errorf("knowledge runtime is not initialized")
	}
	if !r.mutationEnabled {
		return Event{}, fmt.Errorf("public memory mutations are disabled")
	}
	event, err := r.worker.Apply(ctx, command)
	if err != nil {
		return Event{}, err
	}
	r.mu.Lock()
	reloader := r.reloader
	r.mu.Unlock()
	if reloader == nil {
		return event, nil
	}
	if err := reloader.Reload(); err != nil {
		r.mu.Lock()
		r.projectionHealth = "reload_failed"
		r.mu.Unlock()
		return event, fmt.Errorf("event applied but knowledge reload failed: %w", err)
	}
	r.mu.Lock()
	r.projectionHealth = "ok"
	r.mu.Unlock()
	return event, nil
}

func (r *Runtime) Close() error {
	if r == nil || r.store == nil {
		return nil
	}
	if closer, ok := r.store.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}
