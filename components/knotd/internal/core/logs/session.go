package logs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

const (
	maxLine       = 64 << 10
	readerBufSize = 32 << 10
)

type Session struct {
	Stdio   *Stdio
	Drained <-chan struct{}

	ctx    context.Context
	cancel context.CancelFunc

	wsID    values.WorkspaceID
	service values.ServiceName

	outR *os.File
	outW *os.File

	errR *os.File
	errW *os.File

	sink Sink

	commitOnce sync.Once
	writerOnce sync.Once
	readerOnce sync.Once

	drained chan struct{}

	errMu   sync.Mutex
	pumpErr error
}

func (s *Session) closeReader(r *os.File, stream Stream) {
	if err := r.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		s.setError(fmt.Errorf(
			"close %d reader: %w",
			stream,
			err,
		))
	}
}

func (s *Session) Commit(started bool) {
	s.commitOnce.Do(func() {
		// Release parent-side write handles.
		s.closeWriters()

		if !started {
			s.closeReaders()
			close(s.drained)
			s.cancel()
			return
		}

		readers := []struct {
			file   *os.File
			stream Stream
		}{
			{file: s.outR, stream: StreamStdout},
			{file: s.errR, stream: StreamStderr},
		}

		var wg sync.WaitGroup

		for _, reader := range readers {
			wg.Add(1)

			go func(r *os.File, stream Stream) {
				defer wg.Done()
				defer s.closeReader(r, stream)

				if err := s.pump(s.ctx, r, stream); err != nil {
					if s.ctx.Err() == nil {
						s.setError(fmt.Errorf("%d: %w", stream, err))
					}
				}
			}(reader.file, reader.stream)
		}

		go func() {
			wg.Wait()
			close(s.drained)
			s.cancel()
		}()
	})
}

func (s *Session) pump(ctx context.Context, r io.Reader, st Stream) error {
	br := bufio.NewReaderSize(r, readerBufSize)

	var (
		acc  []byte
		errs error
	)

	emit := func(line []byte, partial bool) {
		rec := &LogRecord{
			Workspace: s.wsID,
			Stream:    st,
			Service:   s.service,
			Timestamp: time.Now(),
			Line:      bytes.Clone(line),
			Partial:   partial,
		}

		if err := s.sink.Publish(ctx, rec); err != nil {
			if errs == nil {
				errs = fmt.Errorf(
					"publish %s log: %w",
					s.service,
					err,
				)
			}
		}
	}

	for {
		chunk, readErr := br.ReadSlice('\n')

		// Split oversized lines into bounded records.
		for len(chunk) > 0 {
			// Keep the newline out of the line-size limit.
			if chunk[len(chunk)-1] == '\n' && readErr == nil {
				content := chunk[:len(chunk)-1]

				for len(content) > 0 {
					remaining := maxLine - len(acc)
					n := min(len(content), remaining)

					acc = append(acc, content[:n]...)
					content = content[n:]

					if len(acc) == maxLine {
						emit(acc, true)
						acc = acc[:0]
					}
				}

				break
			}

			remaining := maxLine - len(acc)
			n := min(len(chunk), remaining)

			acc = append(acc, chunk[:n]...)
			chunk = chunk[n:]

			if len(acc) == maxLine {
				emit(acc, true)
				acc = acc[:0]
			}
		}

		switch {
		case readErr == nil:
			// A complete line was received.
			line := bytes.TrimSuffix(acc, []byte{'\n'})
			line = bytes.TrimSuffix(line, []byte{'\r'})

			// Empty lines are valid log records.
			emit(line, false)
			acc = acc[:0]

		case errors.Is(readErr, bufio.ErrBufferFull):
			// Continue reading the same logical line.
			continue

		case errors.Is(readErr, io.EOF):
			// Flush the final unterminated line.
			if len(acc) > 0 {
				emit(acc, false)
			}

			return errs

		default:
			return errors.Join(
				errs,
				fmt.Errorf("read log pipe: %w", readErr),
			)
		}
	}
}

func (s *Session) ForceClose() {
	s.cancel()
	s.closeWriters()
	s.closeReaders()
}

func (s *Session) closeWriters() {
	s.writerOnce.Do(func() {
		_ = s.outW.Close()
		_ = s.errW.Close()
	})
}

func (s *Session) closeReaders() {
	s.readerOnce.Do(func() {
		_ = s.outR.Close()
		_ = s.errR.Close()
	})
}

func (s *Session) setError(err error) {
	s.errMu.Lock()
	defer s.errMu.Unlock()

	s.pumpErr = errors.Join(s.pumpErr, err)
}

// Err returns errors encountered by the log pumps.
// It should normally be inspected after Drained is closed.
func (s *Session) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()

	return s.pumpErr
}
