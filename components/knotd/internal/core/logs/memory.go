package logs

import (
	"context"
	"errors"
)

var (
	ErrNilRecord = errors.New("nil log record")
)

type MemorySink struct {
	records chan *LogRecord
}

func NewMemorySink(capacity int) (*MemorySink, error) {
	if capacity <= 0 {
		return nil, errors.New("logs: capacity must be positive")
	}

	return &MemorySink{
		records: make(chan *LogRecord, capacity),
	}, nil
}

func (s *MemorySink) Publish(
	ctx context.Context,
	rec *LogRecord,
) error {
	if rec == nil {
		return ErrNilRecord
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()

	case s.records <- rec:
		// Prefer cancellation if it happened concurrently with publishing.
		if err := ctx.Err(); err != nil {
			return err
		}

		return nil
	}
}

func (s *MemorySink) Records() <-chan *LogRecord {
	return s.records
}
