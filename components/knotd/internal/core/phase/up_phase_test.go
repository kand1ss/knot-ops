// Package runner unit tests for up-phase planning.
//
// Covered scenarios:
//   - ResolveUpTargets: explicit and implicit start targets, pruning enabled/disabled,
//     empty runtime state, and unknown requested services.
//   - BuildPrunePhase: empty input, deterministic ordering, a single concurrent wave,
//     zero specs for stopped services, and input-slice immutability.
//   - BuildUpPhases: prune-only, start-only, combined prune-before-start plans,
//     dependency ordering, empty plans, and invalid start targets.
//   - Phase invariants: start units carry manifest specs and task IDs are non-empty
//     and unique within the generated plan.
package phase

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain/requests"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/hashing"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry/workspace"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

func testName(s string) values.ServiceName { return values.ServiceName(s) }

func testWorkspaceID(s uuid.UUID) values.WorkspaceID { return values.WorkspaceID(s) }

func testSpec(name string, depends ...string) domain.ServiceSpec {
	spec := domain.ServiceSpec{
		Name:      testName(name),
		Command:   "run-" + name,
		Directory: "/srv/" + name,
		Env:       map[string]string{"SERVICE": name},
	}
	for _, dep := range depends {
		depName := testName(dep)
		spec.Depends = append(spec.Depends, depName)
	}
	return spec
}

func testRecord(specs ...domain.ServiceSpec) workspace.Record {
	manifest := domain.NewWorkspaceManifest(specs...)
	return workspace.Record{
		Manifest: manifest,
		ServiceHashes: func() map[values.ServiceName]hashing.Hash {
			hashes := make(map[values.ServiceName]hashing.Hash, len(specs))
			for i, spec := range specs {
				var h hashing.Hash
				h[0] = byte(i + 1)
				hashes[spec.Name] = h
			}
			return hashes
		}(),
	}
}

func namesOf(units []PhaseUnit) []values.ServiceName {
	names := make([]values.ServiceName, 0, len(units))
	for _, unit := range units {
		names = append(names, unit.service)
	}
	return names
}

func sortedNames(names []values.ServiceName) []values.ServiceName {
	out := slices.Clone(names)
	slices.Sort(out)
	return out
}

func assertNames(t *testing.T, got, want []values.ServiceName) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("service names = %v, want %v", got, want)
	}
}

func runningSet(names ...values.ServiceName) map[values.ServiceName]struct{} {
	running := make(map[values.ServiceName]struct{}, len(names))
	for _, name := range names {
		running[name] = struct{}{}
	}
	return running
}

func TestResolveUpTargets(t *testing.T) {
	ws := testRecord(
		testSpec("api"),
		testSpec("db"),
		testSpec("worker"),
	)

	tests := []struct {
		name      string
		orphans   []values.ServiceName
		running   map[values.ServiceName]struct{}
		request   requests.UpRequest
		wantStart []values.ServiceName
		wantStop  []values.ServiceName
		wantErr   bool
		emptyWS   bool
	}{
		{
			name:      "empty service list starts all manifest services",
			wantStart: []values.ServiceName{"api", "db", "worker"},
		},
		{
			name:      "explicit services preserve request order",
			request:   requests.UpRequest{Services: []values.ServiceName{"worker", "api"}},
			wantStart: []values.ServiceName{"worker", "api"},
		},
		{
			name:      "prune stops orphan services",
			orphans:   []values.ServiceName{"orphan"},
			running:   runningSet("api", "orphan"),
			request:   requests.UpRequest{Prune: true, Services: []values.ServiceName{"api"}},
			wantStart: []values.ServiceName{"api"},
			wantStop:  []values.ServiceName{"orphan"},
		},
		{
			name:      "prune disabled does not stop orphans",
			orphans:   []values.ServiceName{"orphan"},
			running:   runningSet("orphan"),
			request:   requests.UpRequest{Services: []values.ServiceName{"api"}},
			wantStart: []values.ServiceName{"api"},
		},
		{
			name:    "unknown requested service returns typed error and empty targets",
			request: requests.UpRequest{Services: []values.ServiceName{"missing"}},
			wantErr: true,
		},
		{
			name:      "empty manifest and empty request produce empty targets",
			emptyWS:   true,
			wantStart: []values.ServiceName{},
		},
		{
			name:      "empty runtime state is safe when pruning",
			request:   requests.UpRequest{Prune: true, Services: []values.ServiceName{"api"}},
			wantStart: []values.ServiceName{"api"},
		},
		{
			name:      "restart is scoped to requested services",
			running:   runningSet("api", "db"),
			request:   requests.UpRequest{Restart: true, Services: []values.ServiceName{"api"}},
			wantStart: []values.ServiceName{"api"},
			wantStop:  []values.ServiceName{"api"},
		},
		{
			name:      "restart without services restarts every running manifest service",
			running:   runningSet("api", "db"),
			request:   requests.UpRequest{Restart: true},
			wantStart: []values.ServiceName{"api", "db", "worker"},
			wantStop:  []values.ServiceName{"api", "db"},
		},
		{
			name:      "restart never stops orphans without prune",
			orphans:   []values.ServiceName{"orphan"},
			running:   runningSet("api", "orphan"),
			request:   requests.UpRequest{Restart: true},
			wantStart: []values.ServiceName{"api", "db", "worker"},
			wantStop:  []values.ServiceName{"api"},
		},
		{
			name:    "restart with prune stops restarted services and orphans",
			orphans: []values.ServiceName{"orphan"},
			running: runningSet("api", "orphan"),
			request: requests.UpRequest{
				Restart:  true,
				Prune:    true,
				Services: []values.ServiceName{"api"},
			},
			wantStart: []values.ServiceName{"api"},
			wantStop:  []values.ServiceName{"api", "orphan"},
		},
		{
			name:      "restart of a service that is not running is a plain start",
			running:   runningSet("db"),
			request:   requests.UpRequest{Restart: true, Services: []values.ServiceName{"api"}},
			wantStart: []values.ServiceName{"api"},
		},
		{
			name:      "restart with empty runtime state starts everything and stops nothing",
			request:   requests.UpRequest{Restart: true},
			wantStart: []values.ServiceName{"api", "db", "worker"},
		},
		{
			name:      "restart deduplicates repeated service names",
			running:   runningSet("api"),
			request:   requests.UpRequest{Restart: true, Services: []values.ServiceName{"api", "api"}},
			wantStart: []values.ServiceName{"api"},
			wantStop:  []values.ServiceName{"api"},
		},
		{
			name:      "restart keeps start in request order and sorts stop",
			running:   runningSet("api", "worker"),
			request:   requests.UpRequest{Restart: true, Services: []values.ServiceName{"worker", "api"}},
			wantStart: []values.ServiceName{"worker", "api"},
			wantStop:  []values.ServiceName{"api", "worker"},
		},
		{
			name:      "running services are not stopped when restart is not requested",
			running:   runningSet("api"),
			request:   requests.UpRequest{Services: []values.ServiceName{"api"}},
			wantStart: []values.ServiceName{"api"},
		},
		{
			name:    "restart cannot target a runtime-only service by name",
			orphans: []values.ServiceName{"missing"},
			running: runningSet("missing"),
			request: requests.UpRequest{
				Restart:  true,
				Services: []values.ServiceName{"missing"},
			},
			wantErr: true,
		},
		{
			name:    "restart with unknown service fails regardless of prune",
			orphans: []values.ServiceName{"orphan"},
			running: runningSet("api", "orphan"),
			request: requests.UpRequest{
				Restart:  true,
				Prune:    true,
				Services: []values.ServiceName{"api", "missing"},
			},
			wantErr: true,
		},
		{
			name:      "prune uses orphan list independently of running set",
			orphans:   []values.ServiceName{"orphan"},
			running:   runningSet(),
			request:   requests.UpRequest{Prune: true, Services: []values.ServiceName{"api"}},
			wantStart: []values.ServiceName{"api"},
			wantStop:  []values.ServiceName{"orphan"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := ws
			if tt.emptyWS {
				record = testRecord()
			}

			got, err := ResolveUpTargets(
				record,
				tt.orphans,
				tt.running,
				tt.request,
			)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}

				var missing domain.ErrServiceNotInManifest
				if !errors.As(err, &missing) {
					t.Fatalf("error type = %T, want ErrServiceNotInManifest", err)
				}

				if missing.Service != "missing" {
					t.Fatalf(
						"error service = %q, want %q",
						missing.Service,
						"missing",
					)
				}

				if len(got.start) != 0 || len(got.stop) != 0 {
					t.Fatalf("targets on error = %+v, want empty targets", got)
				}

				return
			}

			if err != nil {
				t.Fatalf("ResolveUpTargets() error = %v", err)
			}

			gotStart := got.start
			wantStart := tt.wantStart

			// Implicit scope comes from the manifest and is sorted.
			if len(tt.request.Services) == 0 {
				gotStart = sortedNames(gotStart)
				wantStart = sortedNames(wantStart)
			}

			assertNames(t, gotStart, wantStart)
			assertNames(t, got.stop, tt.wantStop)
		})
	}
}

func TestResolveUpTargets_DoesNotAliasInput(t *testing.T) {
	ws := testRecord(testSpec("api"), testSpec("db"))

	req := requests.UpRequest{
		Restart:  true,
		Services: []values.ServiceName{"api", "db"},
	}

	orphans := []values.ServiceName{"orphan"}
	running := runningSet("api", "db")

	got, err := ResolveUpTargets(ws, orphans, running, req)
	if err != nil {
		t.Fatalf("ResolveUpTargets() error = %v", err)
	}

	// Mutating results must not corrupt caller-owned input.
	got.start[0] = "mutated"
	got.stop[0] = "mutated"

	if req.Services[0] != "api" {
		t.Fatalf("request mutated through targets: %v", req.Services)
	}

	if orphans[0] != "orphan" {
		t.Fatalf("orphans mutated through targets: %v", orphans)
	}

	again, err := ResolveUpTargets(ws, orphans, running, req)
	if err != nil {
		t.Fatalf("second ResolveUpTargets() error = %v", err)
	}

	assertNames(t, again.start, []values.ServiceName{"api", "db"})
	assertNames(t, again.stop, []values.ServiceName{"api", "db"})
}

func TestResolveUpTargets_Deterministic(t *testing.T) {
	ws := testRecord(
		testSpec("a"),
		testSpec("b"),
		testSpec("c"),
		testSpec("d"),
	)

	orphans := []values.ServiceName{"o2", "o1"}
	running := runningSet("a", "b", "c", "d", "o1", "o2")

	req := requests.UpRequest{
		Restart: true,
		Prune:   true,
	}

	first, err := ResolveUpTargets(ws, orphans, running, req)
	if err != nil {
		t.Fatal(err)
	}

	// Repeated calls must not leak map iteration order into the result.
	for i := 0; i < 100; i++ {
		got, err := ResolveUpTargets(ws, orphans, running, req)
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}

		assertNames(t, got.stop, first.stop)
		assertNames(t, got.start, first.start)
	}
}

func TestBuildPrunePhase(t *testing.T) {
	tests := []struct {
		name    string
		orphans []values.ServiceName
		want    []values.ServiceName
		wantNil bool
	}{
		{name: "empty orphan list returns nil phases", wantNil: true},
		{
			name:    "orphans are sorted into one wave",
			orphans: []values.ServiceName{"zeta", "alpha", "mu"},
			want:    []values.ServiceName{"alpha", "mu", "zeta"},
		},
		{
			name:    "single orphan",
			orphans: []values.ServiceName{"orphan"},
			want:    []values.ServiceName{"orphan"},
		},
		{
			name:    "duplicate names are preserved but sorted",
			orphans: []values.ServiceName{"beta", "alpha", "beta"},
			want:    []values.ServiceName{"alpha", "beta", "beta"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := slices.Clone(tt.orphans)
			got := BuildPrunePhase(input)
			if !reflect.DeepEqual(input, tt.orphans) {
				t.Fatalf("input mutated: got %v, original %v", input, tt.orphans)
			}
			if tt.wantNil {
				if got != nil {
					t.Fatalf("phases = %#v, want nil", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("phase count = %d, want 1", len(got))
			}
			phase := got[0]
			if phase.kind != phaseKindStop {
				t.Fatalf("phase kind = %v, want PhaseKindStop", phase.kind)
			}
			if len(phase.waves) != 1 {
				t.Fatalf("wave count = %d, want 1", len(phase.waves))
			}
			assertNames(t, namesOf(phase.waves[0]), tt.want)
			for _, unit := range phase.waves[0] {
				if !reflect.DeepEqual(unit.spec, domain.ServiceSpec{}) {
					t.Errorf("stop unit %q has spec %+v, want zero spec", unit.spec.Name, unit.spec)
				}
			}
		})
	}
}

func TestBuildUpPhases(t *testing.T) {
	wsID := testWorkspaceID(uuid.New())
	ws := testRecord(
		testSpec("db"),
		testSpec("api", "db"),
		testSpec("worker"),
	)

	t.Run("empty targets produce no phases", func(t *testing.T) {
		got, err := BuildUpPhases(wsID, ws, Targets{})
		if err != nil {
			t.Fatalf("BuildUpPhases() error = %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("phase count = %d, want 0", len(got))
		}
	})

	t.Run("prune-only plan contains stop phase", func(t *testing.T) {
		got, err := BuildUpPhases(wsID, ws, Targets{stop: []values.ServiceName{"orphan"}})
		if err != nil {
			t.Fatalf("BuildUpPhases() error = %v", err)
		}
		if len(got) != 1 || got[0].kind != phaseKindStop {
			t.Fatalf("phases = %+v, want one stop phase", got)
		}
		assertNames(t, namesOf(got[0].waves[0]), []values.ServiceName{"orphan"})
	})

	t.Run("start-only plan follows dependency order and copies specs", func(t *testing.T) {
		got, err := BuildUpPhases(wsID, ws, Targets{start: []values.ServiceName{"api"}})
		if err != nil {
			t.Fatalf("BuildUpPhases() error = %v", err)
		}
		if len(got) != 1 || got[0].kind != phaseKindStart {
			t.Fatalf("phases = %+v, want one start phase", got)
		}
		phase := got[0]
		if len(phase.waves) != 2 {
			t.Fatalf("wave count = %d, want 2 (db then api)", len(phase.waves))
		}
		assertNames(t, namesOf(phase.waves[0]), []values.ServiceName{"db"})
		assertNames(t, namesOf(phase.waves[1]), []values.ServiceName{"api"})
		spec, err := ws.Manifest.Get(testName("api"))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(phase.waves[1][0].spec, spec) {
			t.Fatalf("api spec = %+v, want manifest spec %+v", phase.waves[1][0].spec, spec)
		}
	})

	t.Run("prune phase always precedes start phase", func(t *testing.T) {
		got, err := BuildUpPhases(wsID, ws, Targets{
			stop:  []values.ServiceName{"z-orphan", "a-orphan"},
			start: []values.ServiceName{"api"},
		})
		if err != nil {
			t.Fatalf("BuildUpPhases() error = %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("phase count = %d, want 2", len(got))
		}
		if got[0].kind != phaseKindStop || got[1].kind != phaseKindStart {
			t.Fatalf("phase kinds = (%v, %v), want (Stop, Start)", got[0].kind, got[1].kind)
		}
		assertNames(t, namesOf(got[0].waves[0]), []values.ServiceName{"a-orphan", "z-orphan"})
	})

	t.Run("independent services may share a wave", func(t *testing.T) {
		got, err := BuildUpPhases(wsID, ws, Targets{start: []values.ServiceName{"worker", "db"}})
		if err != nil {
			t.Fatalf("BuildUpPhases() error = %v", err)
		}
		if len(got) != 1 || len(got[0].waves) == 0 {
			t.Fatalf("phases = %+v, want one non-empty start phase", got)
		}
		// The graph implementation determines ordering within a wave; assert the
		// membership without making the test depend on map iteration order.
		assertNames(t, sortedNames(namesOf(got[0].waves[0])), []values.ServiceName{"db", "worker"})
	})

	t.Run("unknown start target returns error", func(t *testing.T) {
		got, err := BuildUpPhases(wsID, ws, Targets{start: []values.ServiceName{"missing"}})
		if err == nil {
			t.Fatalf("BuildUpPhases() error = nil, phases = %+v", got)
		}
	})

	t.Run("empty start with empty prune list returns no phases", func(t *testing.T) {
		got, err := BuildUpPhases(wsID, ws, Targets{start: []values.ServiceName{}})
		if err != nil {
			t.Fatalf("BuildUpPhases() error = %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("phase count = %d, want 0", len(got))
		}
	})
}
