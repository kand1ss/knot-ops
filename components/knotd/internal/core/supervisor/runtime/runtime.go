package runtime

import (
	"context"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
)

type Status struct {
	Alive    bool
	ExitCode *int32
	Metadata map[string]string
}

type RunHandle interface {
	ID() string
	Exited() <-chan struct{}

	Stop(ctx context.Context, grace time.Duration) error
	Inspect(ctx context.Context) (Status, error)
	DrainLogs() error
}

type Runtime interface {
	Start(ctx context.Context, service domain.ServiceSpec, std *logs.Session) (RunHandle, error)
}
