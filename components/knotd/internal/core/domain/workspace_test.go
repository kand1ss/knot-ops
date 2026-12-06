package domain

import (
	"errors"
	"reflect"
	"testing"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

func newTestServiceSpec(name string) ServiceSpec {
	return ServiceSpec{
		Name: values.ServiceName(name),
	}
}

func TestNewWorkspaceManifest(t *testing.T) {
	t.Run("creates manifest with services", func(t *testing.T) {
		first := newTestServiceSpec("api")
		second := newTestServiceSpec("database")

		manifest := NewWorkspaceManifest(first, second)

		if len(manifest.services) != 2 {
			t.Fatalf("expected 2 services, got %d", len(manifest.services))
		}

		got, err := manifest.Get(first.Name)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name != first.Name {
			t.Fatal("expected original service spec")
		}
	})

	t.Run("creates empty manifest", func(t *testing.T) {
		manifest := NewWorkspaceManifest()
		if len(manifest.services) != 0 {
			t.Fatalf("expected empty manifest, got %d services", len(manifest.services))
		}
	})

	t.Run("last duplicate service wins", func(t *testing.T) {
		first := newTestServiceSpec("api")
		second := newTestServiceSpec("api")

		manifest := NewWorkspaceManifest(first, second)

		got, err := manifest.Get(first.Name)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name != second.Name {
			t.Fatal("expected last appended service to replace previous one")
		}
	})
}

func TestWorkspaceManifest_Append(t *testing.T) {
	t.Run("appends service to empty manifest", func(t *testing.T) {
		manifest := &WorkspaceManifest{}
		service := newTestServiceSpec("api")

		manifest.Append(service)

		got, err := manifest.Get(service.Name)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name != service.Name {
			t.Fatal("expected appended service")
		}
	})

	t.Run("replaces existing service", func(t *testing.T) {
		first := newTestServiceSpec("api")
		second := newTestServiceSpec("api")

		manifest := NewWorkspaceManifest(first)
		manifest.Append(second)

		got, err := manifest.Get(first.Name)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name != second.Name {
			t.Fatal("expected service to be replaced")
		}

		if len(manifest.services) != 1 {
			t.Fatalf("expected 1 service, got %d", len(manifest.services))
		}
	})
}

func TestWorkspaceManifest_Get(t *testing.T) {
	service := newTestServiceSpec("api")
	manifest := NewWorkspaceManifest(service)

	t.Run("returns existing service", func(t *testing.T) {
		got, err := manifest.Get(service.Name)

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name != service.Name {
			t.Fatal("expected original service spec")
		}
	})

	t.Run("returns error for missing service", func(t *testing.T) {
		name := values.ServiceName("missing")

		_, err := manifest.Get(name)
		if err == nil {
			t.Fatal("expected error")
		}

		var target ErrServiceNotInManifest
		if !errors.As(err, &target) {
			t.Fatalf("expected ErrServiceNotInManifest, got %T: %v", err, err)
		}

		if target.Service != name {
			t.Fatalf("expected service name %q, got %q", name, target.Service)
		}
	})

	t.Run("returns error for empty manifest", func(t *testing.T) {
		manifest := NewWorkspaceManifest()

		_, err := manifest.Get(values.ServiceName("api"))

		var target ErrServiceNotInManifest
		if !errors.As(err, &target) {
			t.Fatalf("expected ErrServiceNotInManifest, got %v", err)
		}
	})
}

func TestErrServiceNotInManifest_Error(t *testing.T) {
	name := values.ServiceName("api")
	err := ErrServiceNotInManifest{Service: name}

	expected := `service "api" not exists in manifest`
	if got := err.Error(); got != expected {
		t.Fatalf("expected %q, got %q", expected, got)
	}
}

func TestWorkspaceManifest_SpecWaves(t *testing.T) {
	api := newTestServiceSpec("api")
	database := newTestServiceSpec("database")
	cache := newTestServiceSpec("cache")

	manifest := NewWorkspaceManifest(api, database, cache)

	t.Run("converts waves to service specs", func(t *testing.T) {
		waves := [][]values.ServiceName{
			{api.Name, database.Name},
			{cache.Name},
		}

		got, err := manifest.SpecWaves(waves)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		expected := [][]ServiceSpec{
			{api, database},
			{cache},
		}

		if !reflect.DeepEqual(got, expected) {
			t.Fatalf("unexpected waves:\nexpected: %#v\ngot: %#v", expected, got)
		}
	})

	t.Run("preserves wave order", func(t *testing.T) {
		waves := [][]values.ServiceName{
			{cache.Name, api.Name, database.Name},
		}

		got, err := manifest.SpecWaves(waves)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		expected := []ServiceSpec{cache, api, database}

		if !reflect.DeepEqual(got[0], expected) {
			t.Fatalf("expected order %#v, got %#v", expected, got[0])
		}
	})

	t.Run("returns error for missing service", func(t *testing.T) {
		missing := values.ServiceName("missing")
		waves := [][]values.ServiceName{
			{api.Name},
			{missing},
		}

		got, err := manifest.SpecWaves(waves)

		if err == nil {
			t.Fatal("expected error")
		}
		if got != nil {
			t.Fatal("expected nil result on error")
		}

		var target ErrServiceNotInManifest
		if !errors.As(err, &target) {
			t.Fatalf("expected ErrServiceNotInManifest, got %T: %v", err, err)
		}
		if target.Service != missing {
			t.Fatalf("expected missing service %q, got %q", missing, target.Service)
		}
	})

	t.Run("handles empty waves", func(t *testing.T) {
		got, err := manifest.SpecWaves(nil)

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected empty result, got %#v", got)
		}
	})

	t.Run("preserves empty waves", func(t *testing.T) {
		waves := [][]values.ServiceName{
			{},
			{api.Name},
			{},
		}

		got, err := manifest.SpecWaves(waves)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(got) != 3 {
			t.Fatalf("expected 3 waves, got %d", len(got))
		}
		if len(got[0]) != 0 || len(got[2]) != 0 {
			t.Fatal("expected empty waves to be preserved")
		}
	})
}

func TestWorkspaceManifest_Services(t *testing.T) {
	first := newTestServiceSpec("api")
	second := newTestServiceSpec("database")

	t.Run("returns all services", func(t *testing.T) {
		manifest := NewWorkspaceManifest(first, second)

		got := manifest.Services()

		if len(got) != 2 {
			t.Fatalf("expected 2 services, got %d", len(got))
		}

		found := map[values.ServiceName]bool{}

		for _, service := range got {
			found[service.Name] = true
		}

		if !found[first.Name] || !found[second.Name] {
			t.Fatal("expected all original services")
		}
	})

	t.Run("returns empty slice for empty manifest", func(t *testing.T) {
		manifest := NewWorkspaceManifest()

		got := manifest.Services()

		if got == nil {
			t.Fatal("expected non-nil empty slice")
		}
		if len(got) != 0 {
			t.Fatalf("expected 0 services, got %d", len(got))
		}
	})
}

func TestWorkspaceManifest_ServiceNames(t *testing.T) {
	t.Run("returns sorted service names", func(t *testing.T) {
		manifest := NewWorkspaceManifest(
			newTestServiceSpec("worker"),
			newTestServiceSpec("api"),
			newTestServiceSpec("database"),
		)

		got := manifest.ServiceNames()

		expected := []values.ServiceName{
			"api",
			"database",
			"worker",
		}

		if !reflect.DeepEqual(got, expected) {
			t.Fatalf("expected %v, got %v", expected, got)
		}
	})

	t.Run("returns empty slice for empty manifest", func(t *testing.T) {
		manifest := NewWorkspaceManifest()

		got := manifest.ServiceNames()

		if got == nil {
			t.Fatal("expected non-nil empty slice")
		}
		if len(got) != 0 {
			t.Fatalf("expected 0 names, got %d", len(got))
		}
	})

	t.Run("does not return duplicate names", func(t *testing.T) {
		manifest := NewWorkspaceManifest(
			newTestServiceSpec("api"),
			newTestServiceSpec("api"),
		)

		got := manifest.ServiceNames()

		if len(got) != 1 {
			t.Fatalf("expected 1 unique name, got %d", len(got))
		}
		if got[0] != "api" {
			t.Fatalf("expected api, got %q", got[0])
		}
	})
}

func newCopyTestService(name string) ServiceSpec {
	dependency := values.ServiceName("database")

	return ServiceSpec{
		Name: values.ServiceName(name),
		Depends: []values.ServiceName{
			dependency,
		},
		Env: map[string]string{
			"MODE": "production",
		},
	}
}

func TestWorkspaceManifest_NewWorkspaceManifestCopiesInput(t *testing.T) {
	service := newCopyTestService("api")
	manifest := NewWorkspaceManifest(service)

	// Mutate the original input after construction.
	service.Depends[0] = values.ServiceName("changed")
	service.Env["MODE"] = "changed"

	got, err := manifest.Get(values.ServiceName("api"))
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	if got.Depends[0] != values.ServiceName("database") {
		t.Errorf("Depends[0] = %q, want %q",
			got.Depends[0], "database")
	}

	if got.Env["MODE"] != "production" {
		t.Errorf("Env[MODE] = %q, want %q",
			got.Env["MODE"], "production")
	}
}

func TestWorkspaceManifest_AppendCopiesInput(t *testing.T) {
	manifest := NewWorkspaceManifest()

	service := newCopyTestService("api")
	manifest.Append(service)

	// Mutate the original input after Append.
	service.Depends[0] = values.ServiceName("changed")
	service.Env["MODE"] = "changed"

	got, err := manifest.Get(values.ServiceName("api"))
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	if got.Depends[0] != values.ServiceName("database") {
		t.Errorf("Depends[0] = %q, want %q",
			got.Depends[0], "database")
	}

	if got.Env["MODE"] != "production" {
		t.Errorf("Env[MODE] = %q, want %q",
			got.Env["MODE"], "production")
	}
}

func TestWorkspaceManifest_GetReturnsCopy(t *testing.T) {
	manifest := NewWorkspaceManifest(newCopyTestService("api"))

	got, err := manifest.Get(values.ServiceName("api"))
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	// Mutate the returned value.
	got.Depends[0] = values.ServiceName("changed")
	got.Env["MODE"] = "changed"

	// The manifest must remain unchanged.
	again, err := manifest.Get(values.ServiceName("api"))
	if err != nil {
		t.Fatalf("second Get() error = %v", err)
	}

	if again.Depends[0] != values.ServiceName("database") {
		t.Errorf("Depends[0] = %q, want %q",
			again.Depends[0], "database")
	}

	if again.Env["MODE"] != "production" {
		t.Errorf("Env[MODE] = %q, want %q",
			again.Env["MODE"], "production")
	}
}

func TestWorkspaceManifest_ServicesReturnsCopies(t *testing.T) {
	manifest := NewWorkspaceManifest(newCopyTestService("api"))

	services := manifest.Services()
	if len(services) != 1 {
		t.Fatalf("Services() returned %d services, want 1", len(services))
	}

	services[0].Depends[0] = values.ServiceName("changed")
	services[0].Env["MODE"] = "changed"

	again := manifest.Services()
	if again[0].Depends[0] != values.ServiceName("database") {
		t.Errorf("Depends[0] = %q, want %q",
			again[0].Depends[0], "database")
	}

	if again[0].Env["MODE"] != "production" {
		t.Errorf("Env[MODE] = %q, want %q",
			again[0].Env["MODE"], "production")
	}
}

func TestWorkspaceManifest_SpecWavesReturnsCopies(t *testing.T) {
	manifest := NewWorkspaceManifest(newCopyTestService("api"))

	waves, err := manifest.SpecWaves([][]values.ServiceName{
		{values.ServiceName("api")},
	})
	if err != nil {
		t.Fatalf("SpecWaves() error = %v", err)
	}

	if len(waves) != 1 || len(waves[0]) != 1 {
		t.Fatalf("unexpected waves structure: %#v", waves)
	}

	waves[0][0].Depends[0] = values.ServiceName("changed")
	waves[0][0].Env["MODE"] = "changed"

	again, err := manifest.Get(values.ServiceName("api"))
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	if again.Depends[0] != values.ServiceName("database") {
		t.Errorf("Depends[0] = %q, want %q",
			again.Depends[0], "database")
	}

	if again.Env["MODE"] != "production" {
		t.Errorf("Env[MODE] = %q, want %q",
			again.Env["MODE"], "production")
	}
}
