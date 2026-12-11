package logs

import (
	"context"
)

type Sink interface {
	Publish(ctx context.Context, rec *LogRecord) error
}
