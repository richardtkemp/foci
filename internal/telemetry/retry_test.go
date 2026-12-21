package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// dropFirstServer is an OTLP endpoint that closes the connection without a
// response for the first `drops` requests, then answers 200.
func dropFirstServer(t *testing.T, drops int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) <= drops {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func realExporter(t *testing.T, url string) sdktrace.SpanExporter {
	t.Helper()
	exp, err := otlptracehttp.New(context.Background(),
		otlptracehttp.WithEndpointURL(url+exportPath),
		otlptracehttp.WithTimeout(5*time.Second),
	)
	if err != nil {
		t.Fatalf("exporter: %v", err)
	}
	t.Cleanup(func() { _ = exp.Shutdown(context.Background()) })
	return exp
}

func retrySpans() []sdktrace.ReadOnlySpan {
	return tracetest.SpanStubs{{Name: "turn"}}.Snapshots()
}

// The bare otlptracehttp exporter gives up on a dropped connection: this is
// the loss the wrapper exists to prevent.
func TestBareExporterDropsBatchOnEOF(t *testing.T) {
	srv, n := dropFirstServer(t, 1)
	err := realExporter(t, srv.URL).ExportSpans(context.Background(), retrySpans())
	if err == nil || !isConnDrop(err) {
		t.Fatalf("want a connection-drop error, got %v", err)
	}
	if got := n.Load(); got != 1 {
		t.Fatalf("bare exporter sent %d requests, want 1 (no retry)", got)
	}
}

func TestRetryExporterResendsAfterEOF(t *testing.T) {
	srv, n := dropFirstServer(t, 2)
	exp := retryExporter{SpanExporter: realExporter(t, srv.URL), delays: []time.Duration{0, 0, 0}}
	if err := exp.ExportSpans(context.Background(), retrySpans()); err != nil {
		t.Fatalf("export after two drops: %v", err)
	}
	if got := n.Load(); got != 3 {
		t.Fatalf("server saw %d requests, want 3", got)
	}
}

func TestRetryExporterGivesUpAfterLastDelay(t *testing.T) {
	srv, n := dropFirstServer(t, 100)
	exp := retryExporter{SpanExporter: realExporter(t, srv.URL), delays: []time.Duration{0, 0}}
	if err := exp.ExportSpans(context.Background(), retrySpans()); !isConnDrop(err) {
		t.Fatalf("want the connection-drop error back, got %v", err)
	}
	if got := n.Load(); got != 3 {
		t.Fatalf("server saw %d requests, want 3 (1 + 2 retries)", got)
	}
}

type countingExporter struct {
	sdktrace.SpanExporter
	calls atomic.Int32
	err   error
}

func (c *countingExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error {
	c.calls.Add(1)
	return c.err
}

func TestRetryExporterDoesNotRetryOtherErrors(t *testing.T) {
	inner := &countingExporter{err: errors.New("traces export: 401 Unauthorized")}
	exp := retryExporter{SpanExporter: inner, delays: []time.Duration{0, 0, 0}}
	if err := exp.ExportSpans(context.Background(), retrySpans()); err == nil {
		t.Fatal("want the error back")
	}
	if got := inner.calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}
}

func TestRetryExporterStopsWhenContextEnds(t *testing.T) {
	inner := &countingExporter{err: fmt.Errorf("traces export: Post: %w", io.EOF)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	exp := retryExporter{SpanExporter: inner, delays: []time.Duration{time.Hour}}
	if err := exp.ExportSpans(ctx, retrySpans()); err == nil {
		t.Fatal("want an error")
	}
	if got := inner.calls.Load(); got != 1 {
		t.Fatalf("calls after cancel = %d, want 1", got)
	}
}
