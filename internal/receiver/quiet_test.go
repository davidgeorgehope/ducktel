package receiver

import (
	"bytes"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"

	collecttracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// --quiet drops the per-batch "accepted" line; the batch is still stored.
func TestQuietDropsPerBatchLine(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	raw, err := proto.Marshal(&collecttracev1.ExportTraceServiceRequest{ResourceSpans: []*tracev1.ResourceSpans{{
		ScopeSpans: []*tracev1.ScopeSpans{{Spans: []*tracev1.Span{{
			TraceId: bytes.Repeat([]byte{1}, 16), SpanId: bytes.Repeat([]byte{2}, 8),
			Name: "q", StartTimeUnixNano: 1, EndTimeUnixNano: 2,
		}}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, quiet := range []bool{false, true} {
		buf.Reset()
		c := &spanSink{}
		r, err := New("localhost", 0, c, "", "", func() error { return nil }, 0)
		if err != nil {
			t.Fatal(err)
		}
		r.SetQuiet(quiet)
		if code := postEncoded(r, raw, ""); code != http.StatusOK {
			t.Fatalf("quiet=%v: status %d, want 200", quiet, code)
		}
		if len(c.spans) != 1 {
			t.Fatalf("quiet=%v: stored %d span(s), want 1", quiet, len(c.spans))
		}
		if logged := strings.Contains(buf.String(), "traces accepted"); logged == quiet {
			t.Errorf("quiet=%v: accepted line logged=%v: %q", quiet, logged, buf.String())
		}
	}
}
