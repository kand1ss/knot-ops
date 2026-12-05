package daemon

import (
	"context"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor"
)

type Supervisor interface {
	Events() <-chan supervisor.Event
	Run(ctx context.Context)
}
