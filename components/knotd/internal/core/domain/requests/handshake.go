package requests

import (
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type ManifestSyncState int

const (
	ManifestSyncStateInSync ManifestSyncState = iota
	ManifestSyncStateOutOfSync
	ManifestSyncStateUnregistered
)

type HandshakeRequest struct {
	WorkspaceID values.WorkspaceID
	Manifest    domain.WorkspaceManifest
}

type HandshakeResponse struct {
	State    ManifestSyncState
	Revision string
}
