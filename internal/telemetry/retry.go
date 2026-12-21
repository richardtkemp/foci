package telemetry

import (
	"context"
	"errors"
	"io"
	"syscall"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// retryDelays are the waits before each re-send of a batch whose export
// failed on a dropped connection. Three retries, 7 s of waiting in all, sit
// inside the batch processor's 30 s export deadline; a wait the deadline
// cuts short ends the retries.
var retryDelays = []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}

// retryExporter re-sends a batch whose export failed because the
// connection to the collector dropped (EOF, reset, broken pipe).
//
// otlptracehttp retries only a 429/502/503/504 response and a url.Error
// marked Temporary; a connection the collector closes mid-request (io.EOF,
// e.g. Langfuse restarting or closing an idle keep-alive connection) is
// returned at once, and the batch processor then drops the batch for good.
// Re-sending is safe: span ids are derived (ids.go), and Langfuse absorbs a
// re-sent unchanged span instead of storing a second copy.
type retryExporter struct {
	sdktrace.SpanExporter
	delays []time.Duration
}

func (e retryExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := e.SpanExporter.ExportSpans(ctx, spans)
	for _, d := range e.delays {
		if err == nil || !isConnDrop(err) {
			return err
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
		err = e.SpanExporter.ExportSpans(ctx, spans)
	}
	return err
}

// isConnDrop reports whether err means the connection to the collector
// dropped before a response arrived.
func isConnDrop(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}
