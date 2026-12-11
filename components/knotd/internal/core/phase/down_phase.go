package phase

import (
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/graph"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry/workspace"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

// BuildDownPhase:
//   - Manifest targets + everything that transitively depends on them.
//   - Orphan targets are stopped in a separate prune phase.
func BuildDownPhase(
	wsID values.WorkspaceID,
	ws workspace.Record,
	requested []values.ServiceName,
	orphanServices []values.ServiceName,
) ([]Phase, error) {
	fullShutdown := len(requested) == 0

	// Index orphans by service name, not pointer identity.
	orphanSet := make(map[values.ServiceName]struct{}, len(orphanServices))
	for _, name := range orphanServices {
		orphanSet[name] = struct{}{}
	}

	var manifestTargets []values.ServiceName
	var pruneTargets []values.ServiceName

	if fullShutdown {
		manifestTargets = ws.Manifest.ServiceNames()

		// Deduplicate orphan names by value.
		seen := make(map[values.ServiceName]struct{}, len(orphanServices))
		for _, name := range orphanServices {
			if _, exists := seen[name]; exists {
				continue
			}

			seen[name] = struct{}{}
			pruneTargets = append(pruneTargets, name)
		}
	} else {
		seenManifest := make(map[values.ServiceName]struct{}, len(requested))
		seenOrphans := make(map[values.ServiceName]struct{}, len(requested))

		for _, name := range requested {
			// Prefer Manifest when a service exists there.
			if _, err := ws.Manifest.Get(name); err == nil {
				if _, exists := seenManifest[name]; !exists {
					manifestTargets = append(manifestTargets, name)
					seenManifest[name] = struct{}{}
				}
				continue
			}

			// Otherwise, check whether it is an orphan.
			if _, exists := orphanSet[name]; exists {
				if _, duplicate := seenOrphans[name]; !duplicate {
					pruneTargets = append(pruneTargets, name)
					seenOrphans[name] = struct{}{}
				}
				continue
			}

			// Unknown target.
			_, err := ws.Manifest.Get(name)
			return nil, err
		}
	}

	var phases []Phase

	// Build the dependency graph only when there are Manifest targets.
	if len(manifestTargets) > 0 {
		dag := graph.NewDependencyGraphFromServices(ws.Manifest.Services())

		nameWaves, err := dag.BuildRevertedWavesFor(manifestTargets...)
		if err != nil {
			return nil, err
		}

		phases = append(phases, NewStopPhase(nameWaves))
	}

	// Orphans have no dependency information, so stop them separately.
	if len(pruneTargets) > 0 {
		phases = append(phases, BuildPrunePhase(pruneTargets)...)
	}

	return phases, nil
}
