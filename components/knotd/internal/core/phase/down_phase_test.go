package phase

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

func TestBuildDownPhase(t *testing.T) {
	wsID := testWorkspaceID(uuid.New())

	// Manifest:
	// frontend -> api -> db
	// worker is independent.
	ws := testRecord(
		testSpec("db"),
		testSpec("api", "db"),
		testSpec("frontend", "api"),
		testSpec("worker"),
	)

	// These services exist outside the manifest.
	orphans := []values.ServiceName{
		"orphan-c",
		"orphan-a",
		"orphan-b",
	}

	buildDown := func(requested []values.ServiceName) ([]Phase, error) {
		return BuildDownPhase(wsID, ws, requested, orphans)
	}

	t.Run("requested manifest service and transitive dependents are stopped", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{"api"})
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1", len(got))
		}

		phase := got[0]
		if phase.kind != phaseKindStop {
			t.Fatalf("phase kind = %v, want PhaseKindStop", phase.kind)
		}

		if len(phase.waves) != 2 {
			t.Fatalf("wave count = %d, want 2 (frontend then api)", len(phase.waves))
		}

		assertNames(t, sortedNames(namesOf(phase.waves[0])), []values.ServiceName{"frontend"})
		assertNames(t, sortedNames(namesOf(phase.waves[1])), []values.ServiceName{"api"})

		// db is a dependency of api, not a dependent of api.
		// worker and orphans are unrelated.
		assertAllPhaseNames(t, got, []values.ServiceName{"api", "frontend"})
		assertStopPhaseInvariants(t, got)
	})

	t.Run("transitive dependents are ordered before the requested dependency", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{"db"})
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1", len(got))
		}

		phase := got[0]
		if len(phase.waves) != 3 {
			t.Fatalf("wave count = %d, want 3 (frontend, api, db)", len(phase.waves))
		}

		assertNames(t, sortedNames(namesOf(phase.waves[0])), []values.ServiceName{"frontend"})
		assertNames(t, sortedNames(namesOf(phase.waves[1])), []values.ServiceName{"api"})
		assertNames(t, sortedNames(namesOf(phase.waves[2])), []values.ServiceName{"db"})

		assertStopPhaseInvariants(t, got)
	})

	t.Run("overlapping manifest targets do not duplicate services", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{"api", "db"})
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1", len(got))
		}

		assertAllPhaseNames(t, got, []values.ServiceName{
			"api", "db", "frontend",
		})

		all := allPhaseNames(got)
		sorted := sortedNames(all)

		if len(all) != len(slices.Compact(sorted)) {
			t.Fatalf("stop plan contains duplicate services: %v", all)
		}

		assertStopPhaseInvariants(t, got)
	})

	t.Run("requested orphan is stopped through prune phase", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{"orphan-b"})
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1 prune phase", len(got))
		}

		phase := got[0]
		if phase.kind != phaseKindStop {
			t.Fatalf("phase kind = %v, want PhaseKindStop", phase.kind)
		}

		if len(phase.waves) != 1 {
			t.Fatalf("wave count = %d, want 1", len(phase.waves))
		}

		assertNames(t, namesOf(phase.waves[0]), []values.ServiceName{"orphan-b"})
		assertStopPhaseInvariants(t, got)
	})

	t.Run("requested orphan does not stop other orphans", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{"orphan-a"})
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		assertAllPhaseNames(t, got, []values.ServiceName{"orphan-a"})
		assertStopPhaseInvariants(t, got)
	})

	t.Run("manifest and orphan targets produce separate phases", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{"api", "orphan-b"})
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 2 {
			t.Fatalf("phase count = %d, want 2 (manifest stop + prune)", len(got))
		}

		// Manifest phase must be first.
		manifestPhase := got[0]
		if len(manifestPhase.waves) != 2 {
			t.Fatalf("manifest wave count = %d, want 2", len(manifestPhase.waves))
		}

		assertNames(t, sortedNames(namesOf(manifestPhase.waves[0])), []values.ServiceName{"frontend"})
		assertNames(t, sortedNames(namesOf(manifestPhase.waves[1])), []values.ServiceName{"api"})

		// Prune phase must contain only the requested orphan.
		prunePhase := got[1]
		if len(prunePhase.waves) != 1 {
			t.Fatalf("prune wave count = %d, want 1", len(prunePhase.waves))
		}

		assertNames(t, namesOf(prunePhase.waves[0]), []values.ServiceName{"orphan-b"})

		assertAllPhaseNames(t, got, []values.ServiceName{
			"api", "frontend", "orphan-b",
		})

		assertStopPhaseInvariants(t, got)
	})

	t.Run("empty request stops all manifest services and all orphans", func(t *testing.T) {
		got, err := buildDown(nil)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 2 {
			t.Fatalf("phase count = %d, want 2 (manifest stop + prune)", len(got))
		}

		// Manifest phase.
		var manifestNames []values.ServiceName
		for _, wave := range got[0].waves {
			manifestNames = append(manifestNames, namesOf(wave)...)
		}

		assertNames(t, sortedNames(manifestNames), []values.ServiceName{
			"api", "db", "frontend", "worker",
		})

		// Prune phase: all orphans in one sorted wave.
		if len(got[1].waves) != 1 {
			t.Fatalf("prune wave count = %d, want 1", len(got[1].waves))
		}

		assertNames(t, namesOf(got[1].waves[0]), []values.ServiceName{
			"orphan-a", "orphan-b", "orphan-c",
		})

		all := allPhaseNames(got)
		sorted := sortedNames(all)

		if len(all) != len(slices.Compact(sorted)) {
			t.Fatalf("stop plan contains duplicate services: %v", all)
		}

		assertStopPhaseInvariants(t, got)
	})

	t.Run("empty slice request stops all workspace services", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{})
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		assertAllPhaseNames(t, got, []values.ServiceName{
			"api", "db", "frontend", "orphan-a", "orphan-b", "orphan-c", "worker",
		})
	})

	t.Run("independent requested manifest services can share a wave", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{"worker"})
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 || len(got[0].waves) != 1 {
			t.Fatalf("phases = %+v, want one phase with one wave", got)
		}

		assertNames(t, namesOf(got[0].waves[0]), []values.ServiceName{"worker"})
		assertStopPhaseInvariants(t, got)
	})

	t.Run("unknown requested service returns typed error and no phases", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{"missing"})
		if err == nil {
			t.Fatalf("BuildDownPhase() error = nil, phases = %+v", got)
		}

		var missing domain.ErrServiceNotInManifest
		if !errors.As(err, &missing) {
			t.Fatalf("error type = %T, want domain.ErrServiceNotInManifest", err)
		}

		if missing.Service != "missing" {
			t.Fatalf("error service = %q, want %q", missing.Service, "missing")
		}

		if got != nil {
			t.Fatalf("phases = %+v, want nil on validation error", got)
		}
	})

	t.Run("empty manifest can still stop requested orphans", func(t *testing.T) {
		emptyWS := testRecord()

		got, err := BuildDownPhase(
			wsID,
			emptyWS,
			[]values.ServiceName{"orphan-a"},
			orphans,
		)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1 prune phase", len(got))
		}

		assertAllPhaseNames(t, got, []values.ServiceName{"orphan-a"})
		assertStopPhaseInvariants(t, got)
	})

	t.Run("empty workspace produces no phases", func(t *testing.T) {
		emptyWS := testRecord()

		got, err := BuildDownPhase(
			wsID,
			emptyWS,
			nil,
			nil,
		)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 0 {
			t.Fatalf("phase count = %d, want 0 for an empty workspace", len(got))
		}
	})

	t.Run("unknown service is rejected even when other targets are valid", func(t *testing.T) {
		got, err := buildDown([]values.ServiceName{
			"api",
			"orphan-a",
			"missing",
		})

		if err == nil {
			t.Fatalf("BuildDownPhase() error = nil, phases = %+v", got)
		}

		if got != nil {
			t.Fatalf("phases = %+v, want nil on validation error", got)
		}
	})

	t.Run("multiple requested orphans share one prune phase", func(t *testing.T) {
		orphans := []values.ServiceName{
			values.ServiceName("orphan-a"),
			values.ServiceName("orphan-b"),
			values.ServiceName("orphan-c"),
		}

		got, err := BuildDownPhase(
			wsID,
			ws,
			[]values.ServiceName{
				values.ServiceName("orphan-a"),
				values.ServiceName("orphan-c"),
			},
			orphans,
		)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1", len(got))
		}

		if got[0].kind != phaseKindStop {
			t.Fatalf("phase kind = %v, want PhaseKindStop", got[0].kind)
		}

		if len(got[0].waves) != 1 {
			t.Fatalf("wave count = %d, want 1", len(got[0].waves))
		}

		assertNames(
			t,
			sortedNames(namesOf(got[0].waves[0])),
			[]values.ServiceName{"orphan-a", "orphan-c"},
		)

		assertStopPhaseInvariants(t, got)
	})

	t.Run("duplicate orphan targets are deduplicated", func(t *testing.T) {
		got, err := BuildDownPhase(
			wsID,
			ws,
			[]values.ServiceName{
				values.ServiceName("orphan-a"),
				values.ServiceName("orphan-a"),
				values.ServiceName("orphan-b"),
			},
			[]values.ServiceName{
				values.ServiceName("orphan-a"),
				values.ServiceName("orphan-b"),
				values.ServiceName("orphan-c"),
			},
		)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1", len(got))
		}

		all := namesOf(got[0].waves[0])

		assertNames(
			t,
			sortedNames(all),
			[]values.ServiceName{"orphan-a", "orphan-b"},
		)

		if len(all) != len(slices.Compact(sortedNames(all))) {
			t.Fatalf("duplicate services in prune phase: %v", all)
		}
	})

	t.Run("orphan lookup uses service name value instead of pointer identity", func(t *testing.T) {
		requested := values.ServiceName("orphan-a")
		registered := values.ServiceName("orphan-a")

		got, err := BuildDownPhase(
			wsID,
			ws,
			[]values.ServiceName{requested},
			[]values.ServiceName{registered},
		)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1", len(got))
		}

		assertNames(
			t,
			sortedNames(namesOf(got[0].waves[0])),
			[]values.ServiceName{"orphan-a"},
		)
	})

	t.Run("manifest target takes precedence over orphan with same name", func(t *testing.T) {
		got, err := BuildDownPhase(
			wsID,
			ws,
			[]values.ServiceName{values.ServiceName("api")},
			[]values.ServiceName{
				values.ServiceName("api"),
				values.ServiceName("orphan-a"),
			},
		)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1 manifest stop phase", len(got))
		}

		if len(got[0].waves) != 2 {
			t.Fatalf("wave count = %d, want 2", len(got[0].waves))
		}

		assertNames(
			t,
			sortedNames(namesOf(got[0].waves[0])),
			[]values.ServiceName{"frontend"},
		)

		assertNames(
			t,
			sortedNames(namesOf(got[0].waves[1])),
			[]values.ServiceName{"api"},
		)
	})

	t.Run("full shutdown deduplicates orphan services", func(t *testing.T) {
		emptyWS := testRecord()

		got, err := BuildDownPhase(
			wsID,
			emptyWS,
			nil,
			[]values.ServiceName{
				"orphan-a",
				"orphan-a",
				"orphan-b",
			},
		)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1", len(got))
		}

		assertNames(
			t,
			sortedNames(namesOf(got[0].waves[0])),
			[]values.ServiceName{"orphan-a", "orphan-b"},
		)

		assertStopPhaseInvariants(t, got)
	})

	t.Run("full shutdown stops manifest services and deduplicated orphans", func(t *testing.T) {
		got, err := BuildDownPhase(
			wsID,
			ws,
			nil,
			[]values.ServiceName{
				"orphan-a",
				"orphan-a",
				"orphan-b",
			},
		)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 2 {
			t.Fatalf("phase count = %d, want 2", len(got))
		}

		// All manifest services must be stopped during full shutdown.
		var manifestNames []values.ServiceName
		for _, wave := range got[0].waves {
			manifestNames = append(manifestNames, namesOf(wave)...)
		}

		assertNames(
			t,
			sortedNames(manifestNames),
			sortedNames(ws.Manifest.ServiceNames()),
		)

		// Orphans must be deduplicated and sorted.
		assertNames(
			t,
			sortedNames(namesOf(got[1].waves[0])),
			[]values.ServiceName{"orphan-a", "orphan-b"},
		)

		assertStopPhaseInvariants(t, got)
	})

	t.Run("empty manifest can stop multiple requested orphans", func(t *testing.T) {
		emptyWS := testRecord()

		got, err := BuildDownPhase(
			wsID,
			emptyWS,
			[]values.ServiceName{
				values.ServiceName("orphan-a"),
				values.ServiceName("orphan-b"),
			},
			[]values.ServiceName{
				values.ServiceName("orphan-a"),
				values.ServiceName("orphan-b"),
			},
		)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 1 {
			t.Fatalf("phase count = %d, want 1 prune phase", len(got))
		}

		assertNames(
			t,
			sortedNames(namesOf(got[0].waves[0])),
			[]values.ServiceName{"orphan-a", "orphan-b"},
		)

		assertStopPhaseInvariants(t, got)
	})

	t.Run("empty workspace produces no phases", func(t *testing.T) {
		emptyWS := testRecord()

		got, err := BuildDownPhase(wsID, emptyWS, nil, nil)
		if err != nil {
			t.Fatalf("BuildDownPhase() error = %v", err)
		}

		if len(got) != 0 {
			t.Fatalf("phase count = %d, want 0", len(got))
		}
	})
}

func allPhaseNames(phases []Phase) []values.ServiceName {
	var names []values.ServiceName

	for _, phase := range phases {
		for _, wave := range phase.waves {
			names = append(names, namesOf(wave)...)
		}
	}

	return names
}

func assertAllPhaseNames(
	t *testing.T,
	phases []Phase,
	want []values.ServiceName,
) {
	t.Helper()

	got := sortedNames(allPhaseNames(phases))
	want = sortedNames(want)

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stopped services = %v, want %v", got, want)
	}
}

func assertStopPhaseInvariants(t *testing.T, phases []Phase) {
	t.Helper()

	for _, phase := range phases {
		if phase.kind != phaseKindStop {
			t.Errorf("phase kind = %v, want PhaseKindStop", phase.kind)
		}

		for _, wave := range phase.waves {
			for _, unit := range wave {
				if !reflect.DeepEqual(unit.spec, domain.ServiceSpec{}) {
					t.Errorf(
						"stop unit %q has spec %+v, want zero spec",
						unit.spec.Name,
						unit.spec,
					)
				}
			}
		}
	}
}
