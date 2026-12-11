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
		{name: "zero", capacity: 0},
		{name: "negative", capacity: -1},
		{name: "large negative", capacity: -100},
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

	if got := sink.Len(); got != 0 {
		t.Fatalf("initial buffer length = %d, want 0", got)
	}

	if got := sink.Dropped(); got != 0 {
		t.Fatalf("initial dropped count = %d, want 0", got)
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

	got, err := sink.Read(t.Context())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	if got != record {
		t.Fatal("published record pointer differs from original")
	}
}

func TestMemorySinkPublish_CanceledContext(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySink(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := sink.Publish(ctx, newTestLogRecord())

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Publish error = %v, want %v", err, context.Canceled)
	}

	if got := sink.Len(); got != 0 {
		t.Fatalf("buffer length = %d, want 0", got)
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

	if got := sink.Len(); got != 0 {
		t.Fatalf("buffer length = %d, want 0", got)
	}
}

func TestMemorySinkPublish_DropsOldestWhenBufferIsFull(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySinkWithCapacity(t, 2)

	first := newTestLogRecord()
	second := newTestLogRecord()
	third := newTestLogRecord()

	for _, rec := range []*LogRecord{first, second, third} {
		if err := sink.Publish(t.Context(), rec); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}

	for _, want := range []*LogRecord{second, third} {
		got, err := sink.Read(t.Context())
		if err != nil {
			t.Fatalf("Read: %v", err)
		}

		if got != want {
			t.Fatalf("Read() = %p, want %p", got, want)
		}
	}

	if got := sink.Dropped(); got != 1 {
		t.Fatalf("Dropped() = %d, want 1", got)
	}

	if got := sink.Len(); got != 0 {
		t.Fatalf("buffer length = %d, want 0", got)
	}
}

func TestMemorySinkPublish_NeverBlocksWithoutConsumer(t *testing.T) {
	t.Parallel()

	const (
		capacity  = 4
		publishes = 10_000
	)

	sink := newTestMemorySinkWithCapacity(t, capacity)
	done := make(chan error, 1)

	go func() {
		for range publishes {
			if err := sink.Publish(t.Context(), newTestLogRecord()); err != nil {
				done <- err
				return
			}
		}

		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Publish: %v", err)
		}

	case <-time.After(2 * time.Second):
		t.Fatal("Publish blocked without a consumer")
	}

	if got := sink.Dropped(); got != publishes-capacity {
		t.Fatalf("Dropped() = %d, want %d", got, publishes-capacity)
	}

	if got := sink.Len(); got != capacity {
		t.Fatalf("buffer length = %d, want %d", got, capacity)
	}
}

func TestMemorySinkPublish_ConcurrentPublishTracksDropped(t *testing.T) {
	t.Parallel()

	const (
		capacity    = 16
		publishers  = 8
		perProducer = 100
		total       = publishers * perProducer
	)

	sink := newTestMemorySinkWithCapacity(t, capacity)

	var wg sync.WaitGroup

	for range publishers {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for range perProducer {
				if err := sink.Publish(t.Context(), newTestLogRecord()); err != nil {
					t.Errorf("Publish: %v", err)
					return
				}
			}
		}()
	}

	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent Publish blocked without a consumer")
	}

	if got := sink.Dropped(); got != total-capacity {
		t.Fatalf("Dropped() = %d, want %d", got, total-capacity)
	}

	if got := sink.Len(); got != capacity {
		t.Fatalf("buffer length = %d, want %d", got, capacity)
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
	cancel()

	err := sink.Publish(ctx, newTestLogRecord())

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Publish error = %v, want %v", err, context.Canceled)
	}

	if got := sink.Len(); got != 1 {
		t.Fatalf("buffer length = %d, want 1", got)
	}

	if got := sink.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0", got)
	}

	got, err := sink.Read(t.Context())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	if got != first {
		t.Fatal("existing record was unexpectedly replaced")
	}
}

func TestMemorySinkRead_BlocksUntilRecordAvailable(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySink(t)
	record := newTestLogRecord()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	done := make(chan struct {
		record *LogRecord
		err    error
	}, 1)

	go func() {
		got, err := sink.Read(ctx)
		done <- struct {
			record *LogRecord
			err    error
		}{record: got, err: err}
	}()

	if err := sink.Publish(t.Context(), record); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("Read: %v", result.err)
		}

		if result.record != record {
			t.Fatal("Read returned a different record")
		}

	case <-ctx.Done():
		t.Fatal("Read did not unblock after Publish")
	}
}

func TestMemorySinkRead_CanceledContext(t *testing.T) {
	t.Parallel()

	sink := newTestMemorySink(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	record, err := sink.Read(ctx)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Read error = %v, want %v", err, context.Canceled)
	}

	if record != nil {
		t.Fatalf("Read returned record %p, want nil", record)
	}
}

func TestMemorySinkRead_ConcurrentReaders(t *testing.T) {
	t.Parallel()

	const (
		readers = 8
		records = 100
	)

	sink := newTestMemorySinkWithCapacity(t, records)

	for range records {
		if err := sink.Publish(t.Context(), newTestLogRecord()); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}

	var wg sync.WaitGroup
	var received sync.Map

	for range readers {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for {
				record, err := sink.Read(t.Context())
				if err != nil {
					t.Errorf("Read: %v", err)
					return
				}

				received.Store(record, struct{}{})

				if sink.Len() == 0 {
					return
				}
			}
		}()
	}

	wg.Wait()

	count := 0
	received.Range(func(_, _ any) bool {
		count++
		return true
	})

	if count != records {
		t.Fatalf("received %d unique records, want %d", count, records)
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
