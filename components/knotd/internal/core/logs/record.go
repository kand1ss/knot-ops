package logs

import (
	"io"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type Stream uint8

const (
	StreamStdout Stream = iota
	StreamStderr
)

type Stdio struct {
	Stdout io.Writer
	Stderr io.Writer
}

type LogRecord struct {
	Workspace values.WorkspaceID
	Service   values.ServiceName
	Stream    Stream
	Line      []byte
	Timestamp time.Time
	Partial   bool
}
