package logs

import (
	"context"
	"fmt"
	"os"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type Manager struct {
	sink Sink
}

func NewManager(sink Sink) (*Manager, error) {
	if sink == nil {
		return nil, fmt.Errorf("logs sink is nil")
	}

	return &Manager{
		sink: sink,
	}, nil
}

func (m *Manager) Open(
	ctx context.Context,
	wsID values.WorkspaceID,
	service values.ServiceName,
) (*Session, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}

	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()

		return nil, fmt.Errorf("create stderr pipe: %w", err)
	}

	sCtx, sCancel := context.WithCancel(ctx)
	s := &Session{
		wsID:    wsID,
		service: service,

		ctx:    sCtx,
		cancel: sCancel,

		outR: outR,
		outW: outW,
		errR: errR,
		errW: errW,

		sink:    m.sink,
		drained: make(chan struct{}),
	}

	s.Stdio = &Stdio{
		Stdout: outW,
		Stderr: errW,
	}

	s.Drained = s.drained

	return s, nil
}
