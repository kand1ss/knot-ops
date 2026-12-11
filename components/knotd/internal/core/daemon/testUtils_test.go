package daemon

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/hashing"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry/workspace"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type journal struct {
	mu sync.Mutex
	e  []string
}

func (j *journal) add(s string) { j.mu.Lock(); j.e = append(j.e, s); j.mu.Unlock() }
func (j *journal) all() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.e...)
}
func (j *journal) index(s string) int {
	for i, v := range j.all() {
		if v == s {
			return i
		}
	}
	return -1
}
func (j *journal) count(prefix string) int {
	n := 0
	for _, v := range j.all() {
		if len(v) >= len(prefix) && v[:len(prefix)] == prefix {
			n++
		}
	}
	return n
}

type fakeHandle struct {
	runtime.RunHandle
	name values.ServiceName
	j    *journal
}

func (h *fakeHandle) ID() string { return "pid-" + string(h.name) }
func (h *fakeHandle) Stop(context.Context, time.Duration) error {
	h.j.add("stop:" + string(h.name))
	return nil
}
func (h *fakeHandle) Inspect(ctx context.Context) (runtime.Status, error) {
	h.j.add("inspect:" + string(h.name))

	return runtime.Status{
		Alive: true,
	}, nil
}
func (h *fakeHandle) DrainLogs() error {
	return nil
}

type fakeWsRegistry struct {
	registry.WorkspaceRegistry
	mu   sync.Mutex
	recs map[values.WorkspaceID]workspace.Record
}

func (r *fakeWsRegistry) Get(id values.WorkspaceID) (workspace.Record, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.recs[id]
	return rec, ok
}

type fakeRtRegistry struct {
	registry.RuntimeRegistry
	mu    sync.Mutex
	items map[values.ServiceName]registry.ServiceHandle
}

func (r *fakeRtRegistry) Get(_ values.WorkspaceID, n values.ServiceName) (registry.ServiceHandle, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h, ok := r.items[n]
	return h, ok
}
func (r *fakeRtRegistry) Register(h registry.ServiceHandle) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.items[h.Service]; dup {
		return errors.New("already registered")
	}
	r.items[h.Service] = h
	return nil
}
func (r *fakeRtRegistry) Remove(sh registry.ServiceHandle) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.items, sh.Service)
	return nil
}
func (r *fakeRtRegistry) ListHashes(values.WorkspaceID) map[values.ServiceName]hashing.Hash {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[values.ServiceName]hashing.Hash, len(r.items))
	for n, h := range r.items {
		out[n] = h.Hash
	}
	return out
}
func (r *fakeRtRegistry) has(n values.ServiceName) bool {
	_, ok := r.Get(values.NewWorkspaceId(), n)
	return ok
}

type fakeRuntime struct {
	runtime.Runtime
	j       *journal
	onStart func(ctx context.Context, name values.ServiceName) error // set before Up
}

func (r *fakeRuntime) Start(ctx context.Context, s domain.ServiceSpec, log *logs.Session) (runtime.RunHandle, error) {
	r.j.add("start:" + string(s.Name))
	if r.onStart != nil {
		if err := r.onStart(ctx, s.Name); err != nil {
			return nil, err
		}
	}
	return &fakeHandle{name: s.Name, j: r.j}, nil
}
