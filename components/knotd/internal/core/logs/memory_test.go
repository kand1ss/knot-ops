package logs

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestNewMemorySink_InvalidCapacity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		capacity int
	}{
		{
			name:     "zero",
			capacity: 0,
		},
		{
			name:     "negative",
			capacity: -1,
		},
		{
			name:     "large negative",
			capacity: -100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sink, err := NewMemorySink(tt.capacity)

			if err == nil {
				t.Fatal("expected error, got nil")
			}

			if sink != nil {
				t.Fatal("expected nil sink")
			}
		})
	}
}

func TestNewMemorySink_ValidCapacity(t *testing.T) {
	t.Parallel()

	const capacity = 5

	sink, err := NewMemorySink(capacity)
	if err != nil {
		t.Fatalf("NewMemorySink: %v", err)
	}

	if sink == nil {
		t.Fatal("expected non-nil sink")
	}

	if cap(sink.records) != capacity {
		t.Fatalf("channel capacity = %d, want %d", cap(sink.records), capacity)
	}

	if len(sink.records) != 0 {
		t.Fatalf("initial channel length = %d, want 0", len(sink.records))
	}
}

func TestMemorySinkPublish_NilRecord(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySink(t)

	err := sink.Publish(t.Context(), nil)

	if !errors.Is(err, ErrNilRecord) {
		t.Fatalf("Publish error = %v, want %v", err, ErrNilRecord)
	}
}

func TestMemorySinkPublish_ValidRecord(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySink(t)

	record := newTestLogRecord()

	if err := sink.Publish(t.Context(), record); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	select {
	case got := <-sink.Records():
		if got != record {
			t.Fatal("published record pointer differs from original")
		}

	default:
		t.Fatal("expected published record")
	}
}

func TestMemorySinkPublish_CanceledContext(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySink(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	record := newTestLogRecord()

	err := sink.Publish(ctx, record)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Publish error = %v, want %v", err, context.Canceled)
	}

	if len(sink.Records()) != 0 {
		t.Fatal("record was published despite canceled context")
	}
}

func TestMemorySinkPublish_DeadlineExceeded(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySink(t)

	ctx, cancel := context.WithDeadline(
		t.Context(),
		time.Now().Add(-time.Second),
	)
	defer cancel()

	err := sink.Publish(ctx, newTestLogRecord())

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Publish error = %v, want %v", err, context.DeadlineExceeded)
	}
}

func TestMemorySinkPublish_BlocksWhenBufferIsFull(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySinkWithCapacity(t, 1)

	first := newTestLogRecord()
	second := newTestLogRecord()

	if err := sink.Publish(t.Context(), first); err != nil {
		t.Fatalf("Publish first: %v", err)
	}

	result := make(chan error, 1)

	go func() {
		result <- sink.Publish(t.Context(), second)
	}()

	// The second publish must remain blocked while the buffer is full.
	select {
	case err := <-result:
		t.Fatalf("Publish returned unexpectedly: %v", err)

	case <-time.After(50 * time.Millisecond):
	}

	if got := <-sink.Records(); got != first {
		t.Fatal("received unexpected first record")
	}

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("Publish second: %v", err)
		}

	case <-time.After(time.Second):
		t.Fatal("Publish did not unblock after reading from buffer")
	}

	if got := <-sink.Records(); got != second {
		t.Fatal("received unexpected second record")
	}
}

func TestMemorySinkPublish_FullBufferAndCanceledContext(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySinkWithCapacity(t, 1)

	first := newTestLogRecord()

	if err := sink.Publish(t.Context(), first); err != nil {
		t.Fatalf("Publish first: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())

	result := make(chan error, 1)

	go func() {
		result <- sink.Publish(ctx, newTestLogRecord())
	}()

	// Give the goroutine an opportunity to reach the blocked send.
	time.Sleep(25 * time.Millisecond)
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Publish error = %v, want %v", err, context.Canceled)
		}

	case <-time.After(time.Second):
		t.Fatal("Publish did not unblock after context cancellation")
	}

	if len(sink.Records()) != 1 {
		t.Fatal("unexpected record was published")
	}
}

func TestMemorySinkPublish_ConcurrentPublish(t *testing.T) {
	t.Parallel()

	const (
		capacity    = 16
		publishers  = 8
		perProducer = 100
		total       = publishers * perProducer
	)

	sink := newTestMemorySinkWithCapacity(t, capacity)

	var wg sync.WaitGroup

	for producer := range publishers {
		wg.Add(1)

		go func(producer int) {
			defer wg.Done()

			for sequence := range perProducer {
				record := newTestLogRecord()

				if err := sink.Publish(t.Context(), record); err != nil {
					t.Errorf(
						"producer %d, sequence %d: Publish: %v",
						producer,
						sequence,
						err,
					)
					return
				}
			}
		}(producer)
	}

	received := make([]*LogRecord, 0, total)

	for range total {
		select {
		case record := <-sink.Records():
			received = append(received, record)

		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for published records")
		}
	}

	wg.Wait()

	if len(received) != total {
		t.Fatalf("received %d records, want %d", len(received), total)
	}
}

func TestMemorySinkRecords_ReturnsSameChannel(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySink(t)

	first := sink.Records()
	second := sink.Records()

	if first != second {
		t.Fatal("Records returned different channels")
	}
}

func TestMemorySinkRecords_ChannelIsReadOnly(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySink(t)

	if err := sink.Publish(t.Context(), newTestLogRecord()); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	record, ok := <-sink.Records()
	if !ok {
		t.Fatal("Records channel unexpectedly closed")
	}

	if record == nil {
		t.Fatal("received nil record")
	}
}

func newTestMemorySink(t *testing.T) *MemorySink {
	t.Helper()

	return newTestMemorySinkWithCapacity(t, 4)
}

func newTestMemorySinkWithCapacity(t *testing.T, capacity int) *MemorySink {
	t.Helper()

	sink, err := NewMemorySink(capacity)
	if err != nil {
		t.Fatalf("NewMemorySink: %v", err)
	}

	return sink
}

func newTestLogRecord() *LogRecord {
	return &LogRecord{
		Line: fmt.Appendf(nil, "test-record-%d", time.Now().UnixNano()),
	}
}
