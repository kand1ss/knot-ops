package workspace

import (
	"maps"
	"reflect"
	"sync"
	"testing"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/hashing"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

func assertRecordEqual(t *testing.T, expected, got Record) {
	t.Helper()

	if got.Hash != expected.Hash {
		t.Fatalf("hash mismatch: expected %v, got %v", expected.Hash, got.Hash)
	}

	if !maps.Equal(got.ServiceHashes, expected.ServiceHashes) {
		t.Fatalf("service hashes mismatch: expected %v, got %v", expected.ServiceHashes, got.ServiceHashes)
	}

	if !reflect.DeepEqual(got.Manifest, expected.Manifest) {
		t.Fatalf("manifest mismatch: expected %+v, got %+v", expected.Manifest, got.Manifest)
	}
}

func TestNewInMemoryWorkspaceRegistry(t *testing.T) {
	t.Parallel()

	r := NewInMemoryWorkspaceRegistry()
	if r == nil {
		t.Fatal("expected registry to be non-nil")
	} else {
		if r.workspaces == nil {
			t.Fatal("expected internal workspaces map to be initialized, got nil")
		}
	}
}

func TestInMemoryWorkspaceRegistry_CommitAndGet(t *testing.T) {
	t.Parallel()

	t.Run("happy path: commit and retrieve existing record", func(t *testing.T) {
		t.Parallel()

		r := NewInMemoryWorkspaceRegistry()
		id := values.NewWorkspaceId()

		manifest := domain.NewWorkspaceManifest(domain.ServiceSpec{
			Name:      "web",
			Command:   "go run main.go",
			Directory: "/app",
			Env:       map[string]string{"PORT": "8080"},
		})

		record, err := BuildWorkspaceRecord(manifest)
		if err != nil {
			t.Fatalf("failed to build record: %v", err)
		}

		err = r.Commit(id, record)
		if err != nil {
			t.Error(err)
		}

		got, ok := r.Get(id)
		if !ok {
			t.Fatalf("expected record for id %v to be found", id)
		}
		assertRecordEqual(t, record, got)
	})

	t.Run("fail path: get non-existent record", func(t *testing.T) {
		t.Parallel()

		r := NewInMemoryWorkspaceRegistry()
		nonExistentID := values.NewWorkspaceId()

		got, ok := r.Get(nonExistentID)
		if ok {
			t.Fatalf("expected ok=false for non-existent workspace, got record %+v", got)
		}
		if len(got.ServiceHashes) != 0 || got.Hash != (hashing.Hash{}) {
			t.Fatalf("expected zero-value Record, got %+v", got)
		}
	})

	t.Run("edge case: overwrite existing record", func(t *testing.T) {
		t.Parallel()

		r := NewInMemoryWorkspaceRegistry()
		id := values.NewWorkspaceId()

		initialManifest := domain.NewWorkspaceManifest(domain.ServiceSpec{Name: "v1"})
		initialRecord, _ := BuildWorkspaceRecord(initialManifest)

		updatedManifest := domain.NewWorkspaceManifest(domain.ServiceSpec{Name: "v2"})
		updatedRecord, _ := BuildWorkspaceRecord(updatedManifest)

		err := r.Commit(id, initialRecord)
		if err != nil {
			t.Error(err)
		}

		err = r.Commit(id, updatedRecord)
		if err != nil {
			t.Error(err)
		}

		got, ok := r.Get(id)
		if !ok {
			t.Fatalf("expected record for id %v to exist after overwrite", id)
		}
		assertRecordEqual(t, updatedRecord, got)
	})

	t.Run("edge case: zero value workspace ID", func(t *testing.T) {
		t.Parallel()

		r := NewInMemoryWorkspaceRegistry()
		var zeroID values.WorkspaceID

		manifest := domain.NewWorkspaceManifest(domain.ServiceSpec{Name: "zero-svc"})
		record, _ := BuildWorkspaceRecord(manifest)

		err := r.Commit(zeroID, record)
		if err != nil {
			t.Error(err)
		}

		got, ok := r.Get(zeroID)
		if !ok {
			t.Fatalf("expected record with zero-value WorkspaceId to be stored and retrieved")
		}
		assertRecordEqual(t, record, got)
	})
}

func TestInMemoryWorkspaceRegistry_RaceAndConcurrency(t *testing.T) {
	t.Parallel()

	t.Run("concurrent commits and gets across multiple workspaces", func(t *testing.T) {
		t.Parallel()

		r := NewInMemoryWorkspaceRegistry()
		const goroutines = 20
		const opsPerGoroutine = 100

		manifest := domain.NewWorkspaceManifest(domain.ServiceSpec{Name: "concurrent-svc"})
		record, _ := BuildWorkspaceRecord(manifest)

		var wg sync.WaitGroup
		wg.Add(goroutines * 2)

		for g := range goroutines {
			go func(gID int) {
				defer wg.Done()
				for range opsPerGoroutine {
					id := values.NewWorkspaceId()
					err := r.Commit(id, record)
					if err != nil {
						t.Error(err)
					}
				}
			}(g)
		}

		for range goroutines {
			go func() {
				defer wg.Done()
				for range opsPerGoroutine {
					id := values.NewWorkspaceId()
					_, _ = r.Get(id)
				}
			}()
		}

		wg.Wait()
	})

	t.Run("concurrent reads and writes on the exact same key", func(t *testing.T) {
		t.Parallel()

		r := NewInMemoryWorkspaceRegistry()
		targetID := values.NewWorkspaceId()

		manifest := domain.NewWorkspaceManifest(domain.ServiceSpec{Name: "target-svc"})
		record, _ := BuildWorkspaceRecord(manifest)

		const goroutines = 50
		const iterations = 200

		var wg sync.WaitGroup
		wg.Add(goroutines * 2)

		for g := range goroutines {
			go func(gID int) {
				defer wg.Done()
				for range iterations {
					err := r.Commit(targetID, record)
					if err != nil {
						t.Error(err)
					}
				}
			}(g)
		}

		for range goroutines {
			go func() {
				defer wg.Done()
				for range iterations {
					_, _ = r.Get(targetID)
				}
			}()
		}

		wg.Wait()

		if _, ok := r.Get(targetID); !ok {
			t.Fatal("expected target key to exist after concurrent execution")
		}
	})
}

func TestInMemoryWorkspaceRegistry_Isolation(t *testing.T) {
	t.Parallel()

	r := NewInMemoryWorkspaceRegistry()
	ids := make([]values.WorkspaceID, 10)

	manifest := domain.NewWorkspaceManifest(domain.ServiceSpec{Name: "iso-svc"})
	record, _ := BuildWorkspaceRecord(manifest)

	for i := range ids {
		ids[i] = values.NewWorkspaceId()
		err := r.Commit(ids[i], record)
		if err != nil {
			t.Error(err)
		}
	}

	for i, id := range ids {
		got, ok := r.Get(id)
		if !ok {
			t.Fatalf("expected element %d (id: %v) to exist", i, id)
		}
		assertRecordEqual(t, record, got)
	}
}

func newTestRecord(t *testing.T) Record {
	t.Helper()

	dependency := values.ServiceName("database")

	manifest := domain.NewWorkspaceManifest(domain.ServiceSpec{
		Name: values.ServiceName("api"),
		Depends: []values.ServiceName{
			dependency,
		},
		Env: map[string]string{
			"MODE": "production",
		},
	})

	record, err := BuildWorkspaceRecord(manifest)
	if err != nil {
		t.Fatalf("BuildWorkspaceRecord() error = %v", err)
	}

	return record
}

func TestInMemoryWorkspaceRegistry_CommitCopiesRecord(t *testing.T) {
	registry := &InMemoryWorkspaceRegistry{
		workspaces: make(map[values.WorkspaceID]Record),
	}

	id := values.NewWorkspaceId()
	record := newTestRecord(t)

	if err := registry.Commit(id, record); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	// Mutate the original record after Commit.
	delete(record.ServiceHashes, values.ServiceName("api"))

	// Mutate the original manifest through its public API.
	record.Manifest.Append(domain.ServiceSpec{
		Name: values.ServiceName("worker"),
	})

	got, ok := registry.Get(id)
	if !ok {
		t.Fatal("Get() returned false, want true")
	}

	if _, exists := got.ServiceHashes[values.ServiceName("api")]; !exists {
		t.Error("stored record lost api ServiceHash after original map mutation")
	}

	if _, err := got.Manifest.Get(values.ServiceName("worker")); err == nil {
		t.Error("stored manifest contains worker after original manifest mutation")
	}
}

func TestInMemoryWorkspaceRegistry_CommitCopiesNestedServiceData(t *testing.T) {
	registry := &InMemoryWorkspaceRegistry{
		workspaces: make(map[values.WorkspaceID]Record),
	}

	id := values.NewWorkspaceId()
	record := newTestRecord(t)

	if err := registry.Commit(id, record); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	// Mutate nested data through the original manifest.
	original, err := record.Manifest.Get(values.ServiceName("api"))
	if err != nil {
		t.Fatalf("Manifest.Get() error = %v", err)
	}

	original.Depends[0] = values.ServiceName("changed")
	original.Env["MODE"] = "changed"

	got, ok := registry.Get(id)
	if !ok {
		t.Fatal("Get() returned false, want true")
	}

	service, err := got.Manifest.Get(values.ServiceName("api"))
	if err != nil {
		t.Fatalf("stored Manifest.Get() error = %v", err)
	}

	if service.Depends[0] != values.ServiceName("database") {
		t.Errorf("Depends[0] = %q, want %q",
			service.Depends[0], "database")
	}

	if service.Env["MODE"] != "production" {
		t.Errorf("Env[MODE] = %q, want %q",
			service.Env["MODE"], "production")
	}
}

func TestInMemoryWorkspaceRegistry_GetReturnsCopy(t *testing.T) {
	registry := &InMemoryWorkspaceRegistry{
		workspaces: make(map[values.WorkspaceID]Record),
	}

	id := values.NewWorkspaceId()
	record := newTestRecord(t)

	if err := registry.Commit(id, record); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	got, ok := registry.Get(id)
	if !ok {
		t.Fatal("Get() returned false, want true")
	}

	// Mutate the returned record.
	delete(got.ServiceHashes, values.ServiceName("api"))

	got.Manifest.Append(domain.ServiceSpec{
		Name: values.ServiceName("worker"),
	})

	// Retrieve the record again.
	again, ok := registry.Get(id)
	if !ok {
		t.Fatal("second Get() returned false, want true")
	}

	if _, exists := again.ServiceHashes[values.ServiceName("api")]; !exists {
		t.Error("stored record lost api ServiceHash after Get() result mutation")
	}

	if _, err := again.Manifest.Get(values.ServiceName("worker")); err == nil {
		t.Error("stored manifest contains worker after Get() result mutation")
	}
}

func TestInMemoryWorkspaceRegistry_GetReturnsIndependentNestedData(t *testing.T) {
	registry := &InMemoryWorkspaceRegistry{
		workspaces: make(map[values.WorkspaceID]Record),
	}

	id := values.NewWorkspaceId()
	record := newTestRecord(t)

	if err := registry.Commit(id, record); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	got, ok := registry.Get(id)
	if !ok {
		t.Fatal("Get() returned false, want true")
	}

	service, err := got.Manifest.Get(values.ServiceName("api"))
	if err != nil {
		t.Fatalf("Manifest.Get() error = %v", err)
	}

	// Mutate nested data returned by Get().
	service.Depends[0] = values.ServiceName("changed")
	service.Env["MODE"] = "changed"

	again, ok := registry.Get(id)
	if !ok {
		t.Fatal("second Get() returned false, want true")
	}

	storedService, err := again.Manifest.Get(values.ServiceName("api"))
	if err != nil {
		t.Fatalf("stored Manifest.Get() error = %v", err)
	}

	if storedService.Depends[0] != values.ServiceName("database") {
		t.Errorf("Depends[0] = %q, want %q",
			storedService.Depends[0], "database")
	}

	if storedService.Env["MODE"] != "production" {
		t.Errorf("Env[MODE] = %q, want %q",
			storedService.Env["MODE"], "production")
	}
}
