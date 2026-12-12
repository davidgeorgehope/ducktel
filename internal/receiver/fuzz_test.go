package receiver

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	collectlogsv1 "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectmetricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collecttracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/davidgeorgehope/ducktel/internal/writer"
)

// fuzzInputLimit bounds how much of a mutated input the fuzz target is willing
// to decompress and decode. The production cap is maxBodyBytes (32 MiB);
// TestGzipBombRejected pins that the cap is enforced. Past this limit a single
// input would spend the short CI fuzz budget on copies instead of malformed
// framing, so the target skips it after the oversized-body check.
const fuzzInputLimit = 256 << 10

const (
	kindTraceProto byte = iota
	kindTraceJSON
	kindLogProto
	kindLogJSON
	kindMetricProto
	kindMetricJSON
	kindTraceFallback // no Content-Type: protobuf, then JSON
	kindCount
)

const (
	ctProtobuf = "application/x-protobuf"
	ctJSON     = "application/json"
)

// JSON fixtures. The hex trace id and the timestamp above 2^53 are the cases
// the streaming rewriter exists for; the base64 id is the compatibility path
// (a value that is not valid hex is left for protojson).
const (
	fuzzTraceJSON       = `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"checkout"}}]},"scopeSpans":[{"scope":{"name":"otelhttp","version":"0.1.0"},"spans":[{"traceId":"0102030405060708090a0b0c0d0e0f10","spanId":"0102030405060708","parentSpanId":"1112131415161718","name":"op","startTimeUnixNano":"1700000000000000001","endTimeUnixNano":"1700000000000000002"}]}]}]}`
	fuzzLogJSON         = `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"traceId":"0102030405060708090a0b0c0d0e0f10","spanId":"0102030405060708","body":{"stringValue":"hello"}}]}]}]}`
	fuzzMetricJSON      = `{"resourceMetrics":[{"scopeMetrics":[{"metrics":[{"name":"m","gauge":{"dataPoints":[{"asDouble":1.5,"timeUnixNano":"1700000000000000001"}]}}]}]}]}`
	fuzzBase64TraceJSON = `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"MDEyMzQ1Njc4OWFiY2RlZg==","spanId":"MDEyMzQ1Njc4OWFiY2RlZg=="}]}]}]}`
)

// FuzzDecodeOTLP checks protobuf and JSON decoding for traces, logs, and
// metrics, including the no-Content-Type fallback. A successful decode must
// match an independent unmarshal, preserve every data point, and produce
// finite floats and valid JSON columns.
func FuzzDecodeOTLP(f *testing.F) {
	silenceLogs(f)
	// testdata/fuzz/FuzzDecodeOTLP holds the same seeds on disk. go test runs
	// both; -fuzz mutates them.
	for _, seed := range decodeSeeds(f) {
		f.Add(seed.body, seed.kind)
	}

	f.Fuzz(func(t *testing.T, body []byte, kind byte) {
		if len(body) > fuzzInputLimit && len(body) <= maxBodyBytes {
			t.Skip()
		}
		path, contentType, msg := kindMessage(kind)
		err := decodeOTLP(body, contentType, "", msg)
		code, delivered := deliver(path, body, contentType, "")

		if len(body) > maxBodyBytes {
			if err == nil || !strings.Contains(err.Error(), "exceeds") || code != http.StatusBadRequest {
				t.Fatalf("body of %d bytes: err=%v status=%d, want cap error and 400", len(body), err, code)
			}
			return
		}
		if err != nil {
			if code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400 for %v (%s)", code, err, inputNote(body, contentType))
			}
			return
		}
		if code != http.StatusOK {
			t.Fatalf("status %d, want 200 (%s)", code, inputNote(body, contentType))
		}
		assertIndependentDecode(t, body, contentType, msg)
		assertConverted(t, msg, delivered)
	})
}

// FuzzContentEncoding checks Content-Encoding handling: identity, gzip (any
// case, surrounding whitespace), and anything else. Gzip must be transparent
// — the decoded message equals an independent decode of the decompressed
// payload — and a payload past the 32 MiB cap, or an encoding this receiver
// does not implement, must be rejected.
func FuzzContentEncoding(f *testing.F) {
	silenceLogs(f)
	// testdata/fuzz/FuzzContentEncoding holds the same seeds on disk.
	for _, seed := range encodingSeeds(f) {
		f.Add(seed.body, seed.enc, seed.asJSON)
	}

	f.Fuzz(func(t *testing.T, body []byte, enc string, asJSON bool) {
		if len(body) > fuzzInputLimit && len(body) <= maxBodyBytes {
			t.Skip()
		}
		contentType := ctProtobuf
		if asJSON {
			contentType = ctJSON
		}
		msg := &collecttracev1.ExportTraceServiceRequest{}
		err := decodeOTLP(body, contentType, enc, msg)
		code, delivered := deliver("/v1/traces", body, contentType, enc)

		if len(body) > maxBodyBytes {
			if err == nil || !strings.Contains(err.Error(), "exceeds") || code != http.StatusBadRequest {
				t.Fatalf("body of %d bytes: err=%v status=%d, want cap error and 400", len(body), err, code)
			}
			return
		}
		if len(body) > fuzzInputLimit {
			t.Skip()
		}

		payload, reason := payloadForEncoding(body, enc)
		if reason == "encoding" {
			if err == nil || !strings.Contains(err.Error(), "unsupported content encoding") || code != http.StatusBadRequest {
				t.Fatalf("encoding %q: err=%v status=%d, want unsupported content encoding and 400", enc, err, code)
			}
			return
		}
		if reason != "" {
			if err == nil || code != http.StatusBadRequest {
				t.Fatalf("encoding %q reason %s was accepted: err=%v status=%d", enc, reason, err, code)
			}
			return
		}

		plain := &collecttracev1.ExportTraceServiceRequest{}
		plainErr := decodeOTLP(payload, contentType, "", plain)
		if (err == nil) != (plainErr == nil) || (err == nil && !proto.Equal(msg, plain)) {
			t.Fatalf("encoding %q is not transparent: encoded=%v plain=%v", enc, err, plainErr)
		}
		if err != nil {
			if code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400 for %v", code, err)
			}
			return
		}
		if code != http.StatusOK {
			t.Fatalf("status %d, want 200", code)
		}
		if asJSON {
			assertJSONSpec(t, payload, msg)
		} else {
			fresh := &collecttracev1.ExportTraceServiceRequest{}
			if pErr := proto.Unmarshal(payload, fresh); pErr != nil || !proto.Equal(msg, fresh) {
				t.Fatalf("protobuf payload does not match proto.Unmarshal: %v", pErr)
			}
		}
		assertConverted(t, msg, delivered)
	})
}

// payloadForEncoding is the spec for the bytes unmarshalOTLP decodes.
// "encoding" means the receiver must reject the Content-Encoding.
// "gzip" means the gzip stream is invalid. "cap" means the decompressed
// payload is larger than maxBodyBytes. An empty reason returns the payload.
func payloadForEncoding(body []byte, enc string) ([]byte, string) {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "", "identity":
		return body, ""
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, "gzip"
		}
		defer zr.Close()
		out, err := io.ReadAll(io.LimitReader(zr, int64(maxBodyBytes)+1))
		if err != nil {
			return nil, "gzip"
		}
		if len(out) > maxBodyBytes {
			return nil, "cap"
		}
		return out, ""
	default:
		return nil, "encoding"
	}
}

func assertIndependentDecode(t *testing.T, body []byte, contentType string, msg proto.Message) {
	t.Helper()
	switch contentType {
	case ctProtobuf:
		fresh := msg.ProtoReflect().New().Interface()
		if err := proto.Unmarshal(body, fresh); err != nil {
			t.Fatalf("protobuf success did not match proto.Unmarshal: %v", err)
		}
		if !proto.Equal(msg, fresh) {
			t.Fatal("protobuf decode differs from proto.Unmarshal")
		}
	case ctJSON:
		assertJSONSpec(t, body, msg)
	default:
		fresh := msg.ProtoReflect().New().Interface()
		if err := proto.Unmarshal(body, fresh); err == nil {
			if !proto.Equal(msg, fresh) {
				t.Fatal("fallback protobuf decode differs from proto.Unmarshal")
			}
			return
		}
		assertJSONSpec(t, body, msg)
	}
}

// assertJSONSpec compares the receiver's OTLP/JSON decode with a map walk
// that rewrites hex id fields to base64 and then calls protojson. The two
// implementations share encoding/json's string rules and nothing else, so a
// drift in the streaming rewriter (dropped tokens, missed hex fields, a
// timestamp rounded through float64) fails here.
func assertJSONSpec(t *testing.T, body []byte, msg proto.Message) {
	t.Helper()
	spec := msg.ProtoReflect().New().Interface()
	specErr := decodeJSONSpec(body, spec)
	if specErr != nil {
		t.Fatalf("JSON spec rejected a body the receiver accepted: %v (%s)", specErr, inputNote(body, ctJSON))
	}
	if !proto.Equal(msg, spec) {
		t.Fatalf("JSON decode differs from spec (%s)", inputNote(body, ctJSON))
	}
}

type jsonNum string

func (n jsonNum) MarshalJSON() ([]byte, error) {
	return []byte(n), nil
}

func decodeJSONSpec(body []byte, msg proto.Message) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errTrailingJSON
	}
	rewritten, err := json.Marshal(rewriteHexIDs(v))
	if err != nil {
		return err
	}
	return protojson.Unmarshal(rewritten, msg)
}

var errTrailingJSON = errors.New("unexpected data after the top-level JSON value")

func rewriteHexIDs(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if s, ok := val.(string); ok && hexIDFields[k] {
				if raw, err := hex.DecodeString(s); err == nil {
					out[k] = base64.StdEncoding.EncodeToString(raw)
					continue
				}
			}
			out[k] = rewriteHexIDs(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = rewriteHexIDs(val)
		}
		return out
	case json.Number:
		return jsonNum(t)
	default:
		return v
	}
}

func assertConverted(t *testing.T, msg proto.Message, delivered int) {
	t.Helper()
	switch m := msg.(type) {
	case *collecttracev1.ExportTraceServiceRequest:
		spans := convertSpans(m)
		if len(spans) != countSpans(m) || len(spans) != delivered {
			t.Fatalf("converted %d spans, proto %d, handler delivered %d", len(spans), countSpans(m), delivered)
		}
		for _, sp := range spans {
			assertHex(t, "trace_id", sp.TraceID)
			assertHex(t, "span_id", sp.SpanID)
			assertHex(t, "parent_span_id", sp.ParentSpanID)
			assertFinite(t, "duration_ms", sp.DurationMs)
			if sp.ServiceName == "" {
				t.Fatal("empty service name")
			}
			assertJSON(t, "attributes", sp.Attributes)
			assertJSON(t, "resource_attributes", sp.ResourceAttributes)
			assertJSON(t, "events", sp.Events)
			assertJSON(t, "links", sp.Links)
		}
	case *collectlogsv1.ExportLogsServiceRequest:
		records := convertLogs(m)
		if len(records) != countLogRecords(m) || len(records) != delivered {
			t.Fatalf("converted %d logs, proto %d, handler delivered %d", len(records), countLogRecords(m), delivered)
		}
		for _, rec := range records {
			assertHex(t, "trace_id", rec.TraceID)
			assertHex(t, "span_id", rec.SpanID)
			if rec.ServiceName == "" {
				t.Fatal("empty service name")
			}
			assertJSON(t, "attributes", rec.Attributes)
			assertJSON(t, "resource_attributes", rec.ResourceAttributes)
		}
	case *collectmetricsv1.ExportMetricsServiceRequest:
		points := convertMetrics(m)
		if len(points) != countMetricPoints(m) || len(points) != delivered {
			t.Fatalf("converted %d points, proto %d, handler delivered %d", len(points), countMetricPoints(m), delivered)
		}
		for _, p := range points {
			assertFinite(t, "value_double", p.ValueDouble)
			assertFinite(t, "sum", p.Sum)
			assertFinite(t, "min", p.Min)
			assertFinite(t, "max", p.Max)
			if p.ServiceName == "" {
				t.Fatal("empty service name")
			}
			assertJSON(t, "attributes", p.Attributes)
			assertJSON(t, "resource_attributes", p.ResourceAttributes)
			if p.QuantileValues != "" {
				assertJSON(t, "quantile_values", p.QuantileValues)
			}
			switch p.MetricType {
			case "gauge", "sum":
				assertJSON(t, "exemplars", p.Exemplars)
			case "histogram":
				assertJSON(t, "exemplars", p.Exemplars)
				assertJSON(t, "bucket_counts", p.BucketCounts)
				assertJSON(t, "explicit_bounds", p.ExplicitBounds)
			case "exponential_histogram":
				assertJSON(t, "exemplars", p.Exemplars)
				assertJSON(t, "bucket_counts", p.BucketCounts)
			}
		}
	default:
		t.Fatalf("unexpected message %T", msg)
	}
}

func assertHex(t *testing.T, name, s string) {
	t.Helper()
	if _, err := hex.DecodeString(s); err != nil {
		t.Fatalf("%s %q is not hex: %v", name, s, err)
	}
}

func assertFinite(t *testing.T, name string, v float64) {
	t.Helper()
	if math.IsNaN(v) || math.IsInf(v, 0) {
		t.Fatalf("%s = %v, want a finite float", name, v)
	}
}

func assertJSON(t *testing.T, name, s string) {
	t.Helper()
	if !json.Valid([]byte(s)) {
		t.Fatalf("%s is not JSON: %q", name, s)
	}
}

func countSpans(req *collecttracev1.ExportTraceServiceRequest) int {
	n := 0
	for _, rs := range req.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			n += len(ss.GetSpans())
		}
	}
	return n
}

func countLogRecords(req *collectlogsv1.ExportLogsServiceRequest) int {
	n := 0
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			n += len(sl.GetLogRecords())
		}
	}
	return n
}

func countMetricPoints(req *collectmetricsv1.ExportMetricsServiceRequest) int {
	n := 0
	for _, rm := range req.GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				switch data := m.GetData().(type) {
				case *metricsv1.Metric_Gauge:
					n += len(data.Gauge.GetDataPoints())
				case *metricsv1.Metric_Sum:
					n += len(data.Sum.GetDataPoints())
				case *metricsv1.Metric_Histogram:
					n += len(data.Histogram.GetDataPoints())
				case *metricsv1.Metric_ExponentialHistogram:
					n += len(data.ExponentialHistogram.GetDataPoints())
				case *metricsv1.Metric_Summary:
					n += len(data.Summary.GetDataPoints())
				}
			}
		}
	}
	return n
}

func kindMessage(kind byte) (path, contentType string, msg proto.Message) {
	switch kind % kindCount {
	case kindTraceProto:
		return "/v1/traces", ctProtobuf, &collecttracev1.ExportTraceServiceRequest{}
	case kindTraceJSON:
		return "/v1/traces", ctJSON, &collecttracev1.ExportTraceServiceRequest{}
	case kindLogProto:
		return "/v1/logs", ctProtobuf, &collectlogsv1.ExportLogsServiceRequest{}
	case kindLogJSON:
		return "/v1/logs", ctJSON, &collectlogsv1.ExportLogsServiceRequest{}
	case kindMetricProto:
		return "/v1/metrics", ctProtobuf, &collectmetricsv1.ExportMetricsServiceRequest{}
	case kindMetricJSON:
		return "/v1/metrics", ctJSON, &collectmetricsv1.ExportMetricsServiceRequest{}
	default:
		return "/v1/traces", "", &collecttracev1.ExportTraceServiceRequest{}
	}
}

func decodeOTLP(body []byte, contentType, encoding string, msg proto.Message) error {
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	return unmarshalOTLP(req, msg)
}

type countingConsumer struct {
	spans, logs, points int
}

func (c *countingConsumer) Add(s []writer.TraceSpan) {
	c.spans += len(s)
}
func (c *countingConsumer) AddLogs(s []writer.LogRecord) {
	c.logs += len(s)
}
func (c *countingConsumer) AddMetrics(s []writer.MetricPoint) {
	c.points += len(s)
}
func (c *countingConsumer) n() int { return c.spans + c.logs + c.points }

func deliver(path string, body []byte, contentType, encoding string) (int, int) {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	rec := httptest.NewRecorder()
	c := &countingConsumer{}
	r := &Receiver{consumer: c}
	switch path {
	case "/v1/logs":
		r.handleLogs(rec, req)
	case "/v1/metrics":
		r.handleMetrics(rec, req)
	default:
		r.handleTraces(rec, req)
	}
	return rec.Code, c.n()
}

func silenceLogs(f *testing.F) {
	log.SetOutput(io.Discard)
	f.Cleanup(func() { log.SetOutput(os.Stderr) })
}

func inputNote(body []byte, contentType string) string {
	const max = 80
	snippet := body
	if len(snippet) > max {
		snippet = snippet[:max]
	}
	return fmt.Sprintf("len=%d type=%s prefix=%q", len(body), contentType, snippet)
}

type decodeSeed struct {
	body []byte
	kind byte
}

func decodeSeeds(t testing.TB) []decodeSeed {
	t.Helper()
	trace := mustProto(t, sampleTrace())
	logs := mustProto(t, sampleLogs())
	metrics := mustProto(t, sampleMetrics())
	truncated := trace
	if len(trace) > 1 {
		truncated = trace[:len(trace)/2]
	}
	nested := nestedJSON(24)

	var out []decodeSeed
	add := func(body []byte, kinds ...byte) {
		for _, k := range kinds {
			out = append(out, decodeSeed{body: body, kind: k})
		}
	}
	jsonKinds := []byte{kindTraceJSON, kindLogJSON, kindMetricJSON, kindTraceFallback}
	add(nil, kindTraceProto, kindTraceJSON, kindLogProto, kindLogJSON, kindMetricProto, kindMetricJSON, kindTraceFallback)
	add([]byte("{}"), jsonKinds...)
	add([]byte("{"), jsonKinds...)
	add([]byte("[]"), jsonKinds...)
	add([]byte("null"), jsonKinds...)
	add([]byte(fuzzTraceJSON), kindTraceJSON, kindTraceFallback)
	add([]byte(fuzzLogJSON), kindLogJSON)
	add([]byte(fuzzMetricJSON), kindMetricJSON)
	add([]byte(fuzzBase64TraceJSON), kindTraceJSON, kindTraceFallback)
	add(nested, kindTraceJSON, kindLogJSON, kindMetricJSON)
	add(trace, kindTraceProto, kindTraceFallback)
	add(logs, kindLogProto)
	add(metrics, kindMetricProto)
	add([]byte{0xff, 0xff, 0xff}, kindTraceProto, kindLogProto, kindMetricProto, kindTraceFallback)
	add(truncated, kindTraceProto)
	// Blank, whitespace, and non-string service.name must not come out empty.
	// CI fuzz (FuzzDecodeOTLP/9c6809c350c38e10) failed on that before
	// extractServiceName fell back to "unknown".
	add(mustProto(t, emptyServiceTrace()), kindTraceProto, kindTraceFallback)
	add(mustProto(t, emptyServiceLogs()), kindLogProto)
	add(mustProto(t, emptyServiceMetrics()), kindMetricProto)
	add(mustProto(t, oddServiceTrace()), kindTraceProto)
	return out
}

type encodingSeed struct {
	body   []byte
	enc    string
	asJSON bool
}

func encodingSeeds(t testing.TB) []encodingSeed {
	t.Helper()
	trace := mustProto(t, sampleTrace())
	traceJSON := []byte(fuzzTraceJSON)
	gzTrace := mustGzip(t, trace)
	gzJSON := mustGzip(t, traceJSON)
	gzEmpty := mustGzip(t, nil)
	gzZeros := mustGzip(t, bytes.Repeat([]byte{0}, 32<<10))

	var out []encodingSeed
	add := func(body []byte, enc string, asJSON bool) {
		out = append(out, encodingSeed{body: body, enc: enc, asJSON: asJSON})
	}
	add(nil, "", false)
	add(trace, "", false)
	add(trace, "identity", false)
	add(trace, "IDENTITY", false)
	add(trace, " identity ", false)
	add(gzTrace, "gzip", false)
	add(gzTrace, "GZIP", false)
	add(gzTrace, " gzip ", false)
	add(gzTrace, "gzip\n", false)
	add(trace, "gzip", false)
	add([]byte{0x1f, 0x8b}, "gzip", false)
	add([]byte{0x1f, 0x8b, 0x08, 0x00}, "gzip", false)
	add(gzEmpty, "gzip", false)
	add(gzEmpty, "gzip", true)
	add(gzZeros, "gzip", false)
	add(trace, "br", false)
	add(trace, "deflate", false)
	add(trace, "zstd", false)
	add(trace, "x-gzip", false)
	add(trace, "snappy", false)
	add(gzTrace, "gzip, identity", false)
	add(trace, "gzip;q=1", false)
	add(traceJSON, "", true)
	add(traceJSON, "identity", true)
	add(gzJSON, "gzip", true)
	add(gzJSON, "GZIP", true)
	add(gzJSON, "br", true)
	add([]byte("{}"), "gzip", true)
	add([]byte("{"), "", true)
	return out
}

func TestServiceNameFallback(t *testing.T) {
	if got := convertSpans(emptyServiceTrace())[0].ServiceName; got != "unknown" {
		t.Fatalf("empty service.name = %q, want unknown", got)
	}
	odd := convertSpans(oddServiceTrace())
	if odd[0].ServiceName != "unknown" {
		t.Fatalf("blank and non-string service.name = %q, want unknown", odd[0].ServiceName)
	}
	if odd[1].ServiceName != "api" {
		t.Fatalf("later usable service.name = %q, want api", odd[1].ServiceName)
	}
	if got := convertLogs(emptyServiceLogs())[0].ServiceName; got != "unknown" {
		t.Fatalf("empty log service.name = %q, want unknown", got)
	}
	if got := convertMetrics(emptyServiceMetrics())[0].ServiceName; got != "unknown" {
		t.Fatalf("empty metric service.name = %q, want unknown", got)
	}
	kept := convertSpans(&collecttracev1.ExportTraceServiceRequest{
		ResourceSpans: []*tracev1.ResourceSpans{{
			Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
				strAttr("service.name", " checkout "),
			}},
			ScopeSpans: []*tracev1.ScopeSpans{{Spans: []*tracev1.Span{{Name: "n"}}}},
		}},
	})
	if kept[0].ServiceName != " checkout " {
		t.Fatalf("service.name = %q, want a non-blank value kept as-is", kept[0].ServiceName)
	}
}

func oddServiceTrace() *collecttracev1.ExportTraceServiceRequest {
	return &collecttracev1.ExportTraceServiceRequest{
		ResourceSpans: []*tracev1.ResourceSpans{
			{
				Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
					strAttr("service.name", " \t"),
					{Key: "service.name", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: 7}}},
				}},
				ScopeSpans: []*tracev1.ScopeSpans{{
					Spans: []*tracev1.Span{{
						TraceId: bytes.Repeat([]byte{3}, 16),
						SpanId:  bytes.Repeat([]byte{4}, 8),
						Name:    "odd-svc",
					}},
				}},
			},
			{
				Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
					strAttr("service.name", ""),
					strAttr("service.name", "api"),
				}},
				ScopeSpans: []*tracev1.ScopeSpans{{
					Spans: []*tracev1.Span{{
						TraceId: bytes.Repeat([]byte{5}, 16),
						SpanId:  bytes.Repeat([]byte{6}, 8),
						Name:    "later-svc",
					}},
				}},
			},
		},
	}
}

func emptyServiceTrace() *collecttracev1.ExportTraceServiceRequest {
	return &collecttracev1.ExportTraceServiceRequest{
		ResourceSpans: []*tracev1.ResourceSpans{{
			Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
				strAttr("service.name", ""),
			}},
			ScopeSpans: []*tracev1.ScopeSpans{{
				Spans: []*tracev1.Span{{
					TraceId: bytes.Repeat([]byte{1}, 16),
					SpanId:  bytes.Repeat([]byte{2}, 8),
					Name:    "empty-svc",
				}},
			}},
		}},
	}
}

func emptyServiceLogs() *collectlogsv1.ExportLogsServiceRequest {
	return &collectlogsv1.ExportLogsServiceRequest{
		ResourceLogs: []*logsv1.ResourceLogs{{
			Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
				strAttr("service.name", ""),
			}},
			ScopeLogs: []*logsv1.ScopeLogs{{
				LogRecords: []*logsv1.LogRecord{{
					Body: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: "x"}},
				}},
			}},
		}},
	}
}

func emptyServiceMetrics() *collectmetricsv1.ExportMetricsServiceRequest {
	return &collectmetricsv1.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricsv1.ResourceMetrics{{
			Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
				strAttr("service.name", ""),
			}},
			ScopeMetrics: []*metricsv1.ScopeMetrics{{
				Metrics: []*metricsv1.Metric{{
					Name: "m",
					Data: &metricsv1.Metric_Gauge{Gauge: &metricsv1.Gauge{
						DataPoints: []*metricsv1.NumberDataPoint{{
							Value: &metricsv1.NumberDataPoint_AsInt{AsInt: 1},
						}},
					}},
				}},
			}},
		}},
	}
}

func sampleTrace() *collecttracev1.ExportTraceServiceRequest {
	return &collecttracev1.ExportTraceServiceRequest{
		ResourceSpans: []*tracev1.ResourceSpans{{
			Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
				strAttr("service.name", "checkout"),
				{Key: "load", Value: doubleAttr(math.NaN())},
			}},
			ScopeSpans: []*tracev1.ScopeSpans{{
				Scope: &commonv1.InstrumentationScope{Name: "otelhttp", Version: "0.1.0"},
				Spans: []*tracev1.Span{
					{
						TraceId:           bytes.Repeat([]byte{1}, 16),
						SpanId:            bytes.Repeat([]byte{2}, 8),
						ParentSpanId:      bytes.Repeat([]byte{3}, 8),
						Name:              "op",
						StartTimeUnixNano: 10,
						EndTimeUnixNano:   20,
						Attributes: []*commonv1.KeyValue{
							{Key: "n", Value: doubleAttr(math.Inf(1))},
							{Key: "raw", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_BytesValue{BytesValue: []byte{0xff, 0x00}}}},
							{Key: "items", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_ArrayValue{ArrayValue: &commonv1.ArrayValue{
								Values: []*commonv1.AnyValue{
									{Value: &commonv1.AnyValue_StringValue{StringValue: "a"}},
									{Value: &commonv1.AnyValue_BoolValue{BoolValue: true}},
								},
							}}}},
							{Key: "kv", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_KvlistValue{KvlistValue: &commonv1.KeyValueList{
								Values: []*commonv1.KeyValue{strAttr("inner", "x")},
							}}}},
						},
						Events: []*tracev1.Span_Event{{
							Name: "retry",
							Attributes: []*commonv1.KeyValue{
								{Key: "n", Value: doubleAttr(math.NaN())},
							},
						}},
						Links: []*tracev1.Span_Link{{
							TraceId: bytes.Repeat([]byte{9}, 16),
							SpanId:  bytes.Repeat([]byte{8}, 8),
						}},
					},
					{
						TraceId:           bytes.Repeat([]byte{4}, 16),
						SpanId:            bytes.Repeat([]byte{5}, 8),
						Name:              "backwards",
						StartTimeUnixNano: 50,
						EndTimeUnixNano:   10,
					},
				},
			}},
		}},
	}
}

func sampleLogs() *collectlogsv1.ExportLogsServiceRequest {
	return &collectlogsv1.ExportLogsServiceRequest{
		ResourceLogs: []*logsv1.ResourceLogs{{
			Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
				strAttr("service.name", "api"),
			}},
			ScopeLogs: []*logsv1.ScopeLogs{{
				Scope: &commonv1.InstrumentationScope{Name: "logger", Version: "0.1.0"},
				LogRecords: []*logsv1.LogRecord{{
					TimeUnixNano: 42,
					TraceId:      bytes.Repeat([]byte{1}, 16),
					SpanId:       bytes.Repeat([]byte{2}, 8),
					SeverityText: "ERROR",
					Body:         &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: "boom"}},
					Attributes: []*commonv1.KeyValue{
						{Key: "n", Value: doubleAttr(math.Inf(-1))},
					},
				}},
			}},
		}},
	}
}

func sampleMetrics() *collectmetricsv1.ExportMetricsServiceRequest {
	return &collectmetricsv1.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricsv1.ResourceMetrics{{
			Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
				strAttr("service.name", "checkout"),
			}},
			ScopeMetrics: []*metricsv1.ScopeMetrics{{
				Scope: &commonv1.InstrumentationScope{Name: "otelhttp", Version: "0.1.0"},
				Metrics: []*metricsv1.Metric{
					{
						Name: "gauge.n",
						Data: &metricsv1.Metric_Gauge{Gauge: &metricsv1.Gauge{DataPoints: []*metricsv1.NumberDataPoint{
							{TimeUnixNano: 1, Value: &metricsv1.NumberDataPoint_AsDouble{AsDouble: math.NaN()}},
							{TimeUnixNano: 2, Value: &metricsv1.NumberDataPoint_AsInt{AsInt: 7}, Exemplars: []*metricsv1.Exemplar{{
								TimeUnixNano: 2,
								Value:        &metricsv1.Exemplar_AsDouble{AsDouble: math.Inf(1)},
								TraceId:      bytes.Repeat([]byte{1}, 16),
								SpanId:       bytes.Repeat([]byte{2}, 8),
							}}},
						}}},
					},
					{
						Name: "sum.n",
						Data: &metricsv1.Metric_Sum{Sum: &metricsv1.Sum{
							IsMonotonic:            true,
							AggregationTemporality: metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
							DataPoints: []*metricsv1.NumberDataPoint{
								{TimeUnixNano: 3, Value: &metricsv1.NumberDataPoint_AsDouble{AsDouble: 1.25}},
							},
						}},
					},
					{
						Name: "hist.n",
						Data: &metricsv1.Metric_Histogram{Histogram: &metricsv1.Histogram{
							AggregationTemporality: metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA,
							DataPoints: []*metricsv1.HistogramDataPoint{{
								TimeUnixNano:   4,
								Count:          3,
								Sum:            proto.Float64(math.NaN()),
								Min:            proto.Float64(math.Inf(1)),
								Max:            proto.Float64(math.Inf(-1)),
								BucketCounts:   []uint64{1, 2, 0},
								ExplicitBounds: []float64{1, math.NaN()},
							}},
						}},
					},
					{
						Name: "exp.n",
						Data: &metricsv1.Metric_ExponentialHistogram{ExponentialHistogram: &metricsv1.ExponentialHistogram{
							DataPoints: []*metricsv1.ExponentialHistogramDataPoint{{
								TimeUnixNano: 5,
								Count:        2,
								ZeroCount:    1,
								Scale:        1,
								Sum:          proto.Float64(2),
								Positive:     &metricsv1.ExponentialHistogramDataPoint_Buckets{Offset: 0, BucketCounts: []uint64{1}},
								Negative:     &metricsv1.ExponentialHistogramDataPoint_Buckets{Offset: -1, BucketCounts: []uint64{0, 1}},
							}},
						}},
					},
					{
						Name: "summary.n",
						Data: &metricsv1.Metric_Summary{Summary: &metricsv1.Summary{
							DataPoints: []*metricsv1.SummaryDataPoint{{
								TimeUnixNano: 6,
								Count:        1,
								Sum:          math.NaN(),
								QuantileValues: []*metricsv1.SummaryDataPoint_ValueAtQuantile{
									{Quantile: 0.5, Value: math.Inf(1)},
									{Quantile: math.NaN(), Value: 1},
								},
							}},
						}},
					},
				},
			}},
		}},
	}
}

func strAttr(k, v string) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: k, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: v}}}
}

func doubleAttr(v float64) *commonv1.AnyValue {
	return &commonv1.AnyValue{Value: &commonv1.AnyValue_DoubleValue{DoubleValue: v}}
}

func mustProto(t testing.TB, msg proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustGzip(t testing.TB, b []byte) []byte {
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

func nestedJSON(depth int) []byte {
	var b bytes.Buffer
	for i := 0; i < depth; i++ {
		b.WriteString(`{"a":[`)
	}
	b.WriteByte('1')
	for i := 0; i < depth; i++ {
		b.WriteString(`]}`)
	}
	return b.Bytes()
}
