package receiver

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	collecttracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/davidgeorgehope/ducktel/internal/writer"
)

func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func postEncoded(r *Receiver, body []byte, encoding string) int {
	req := httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	rec := httptest.NewRecorder()
	r.server.Handler.ServeHTTP(rec, req)
	return rec.Code
}

// spanSink keeps the spans a test request delivered.
type spanSink struct {
	mu    sync.Mutex
	spans []writer.TraceSpan
}

func (c *spanSink) Add(s []writer.TraceSpan) {
	c.mu.Lock()
	c.spans = append(c.spans, s...)
	c.mu.Unlock()
}
func (c *spanSink) AddLogs([]writer.LogRecord)      {}
func (c *spanSink) AddMetrics([]writer.MetricPoint) {}

// OTLP/HTTP receivers must accept gzip-compressed bodies (some exporters,
// e.g. Traefik's, always compress).
func TestGzipEncodedBodyAccepted(t *testing.T) {
	c := &spanSink{}
	r, err := New("localhost", 0, c, "", "", func() error { return nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	msg := &collecttracev1.ExportTraceServiceRequest{ResourceSpans: []*tracev1.ResourceSpans{{
		ScopeSpans: []*tracev1.ScopeSpans{{Spans: []*tracev1.Span{{
			TraceId: bytes.Repeat([]byte{1}, 16), SpanId: bytes.Repeat([]byte{2}, 8),
			Name: "gz", StartTimeUnixNano: 1, EndTimeUnixNano: 2,
		}}}},
	}}}
	raw, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if code := postEncoded(r, gzipped(t, raw), "gzip"); code != http.StatusOK {
		t.Fatalf("gzip body: status %d, want 200", code)
	}
	if code := postEncoded(r, raw, ""); code != http.StatusOK {
		t.Fatalf("plain body: status %d, want 200", code)
	}
	if len(c.spans) != 2 {
		t.Fatalf("stored %d span(s), want 2", len(c.spans))
	}
	if code := postEncoded(r, raw, "br"); code != http.StatusBadRequest {
		t.Errorf("unsupported encoding: status %d, want 400", code)
	}
	if code := postEncoded(r, raw, "gzip"); code != http.StatusBadRequest {
		t.Errorf("gzip header on a plain body: status %d, want 400", code)
	}
}

// A small compressed body must not expand past the body cap.
func TestGzipBombRejected(t *testing.T) {
	r, err := New("localhost", 0, &spanSink{}, "", "", func() error { return nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	bomb := gzipped(t, make([]byte, maxBodyBytes+1))
	if len(bomb) >= maxBodyBytes {
		t.Fatalf("test body not compressed: %d bytes", len(bomb))
	}
	if code := postEncoded(r, bomb, "gzip"); code != http.StatusBadRequest {
		t.Errorf("oversized decompressed body: status %d, want 400", code)
	}
}
