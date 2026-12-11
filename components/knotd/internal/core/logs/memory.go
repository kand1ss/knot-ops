package logs

import (
	"context"
	"errors"
	"sync"
)

var (
	ErrNilRecord = errors.New("nil log record")
)

type MemorySink struct {
	mu sync.Mutex

	buffer  []*LogRecord
	head    int
	size    int
	dropped uint64

	// Buffered notification prevents publishers from waiting for readers.
	notify chan struct{}
}

func NewMemorySink(capacity int) (*MemorySink, error) {
	if capacity <= 0 {
		return nil, errors.New("logs: capacity must be positive")
	}

	return &MemorySink{
		buffer: make([]*LogRecord, capacity),
		notify: make(chan struct{}, 1),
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

	s.mu.Lock()

	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}

	capacity := len(s.buffer)

	if s.size == capacity {
		// Drop the oldest record.
		s.buffer[s.head] = nil
		s.head = (s.head + 1) % capacity
		s.size--
		s.dropped++
	}

	tail := (s.head + s.size) % capacity
	s.buffer[tail] = rec
	s.size++

	s.mu.Unlock()

	// Notify a waiting reader without blocking the publisher.
	select {
	case s.notify <- struct{}{}:
	default:
	}

	return nil
}

// Read returns the oldest available record.
// It blocks only while the buffer is empty.
func (s *MemorySink) Read(ctx context.Context) (*LogRecord, error) {
	for {
		s.mu.Lock()

		if s.size > 0 {
			rec := s.buffer[s.head]

			s.buffer[s.head] = nil
			s.head = (s.head + 1) % len(s.buffer)
			s.size--

			hasMore := s.size > 0

			s.mu.Unlock()

			// Wake another reader if records remain.
			if hasMore {
				select {
				case s.notify <- struct{}{}:
				default:
				}
			}

			return rec, nil
		}

		s.mu.Unlock()

		if err := ctx.Err(); err != nil {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()

		case <-s.notify:
		}
	}
}

func (s *MemorySink) Dropped() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.dropped
}

func (s *MemorySink) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.size
}
