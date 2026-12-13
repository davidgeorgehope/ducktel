package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/davidgeorgehope/ducktel/internal/httpauth"
	"github.com/davidgeorgehope/ducktel/internal/keys"
	"github.com/davidgeorgehope/ducktel/internal/query"
	"github.com/davidgeorgehope/ducktel/internal/telemetry"
	"github.com/davidgeorgehope/ducktel/internal/writer"
)

func seedSpan(svc, tenant, traceID string) writer.TraceSpan {
	now := time.Now()
	return writer.TraceSpan{
		TraceID: traceID, SpanID: "s-" + svc, ParentSpanID: "",
		ServiceName: svc, SpanName: "op", SpanKind: "SPAN_KIND_SERVER",
		StartTime: now.UnixMicro(), EndTime: now.UnixMicro(), DurationMs: 5,
		StatusCode: "STATUS_CODE_OK", Attributes: "{}",
		ResourceAttributes: `{"service.name":"` + svc + `","tenant.id":"` + tenant + `"}`,
		Events:             "[]", Links: "[]",
	}
}

// newTestMux seeds a store and returns a mux with /api/* registered, guarded
// by the given token (empty disables auth, matching httpauth.Browser).
func newTestMux(t *testing.T, token string) *http.ServeMux {
	t.Helper()
	return newTestMuxWith(t, token, telemetry.NewFlusher("", ""), nil)
}

// newTestMuxWithFlusher is newTestMux with a caller-supplied Flusher.
func newTestMuxWithFlusher(t *testing.T, token string, flusher *telemetry.Flusher) *http.ServeMux {
	return newTestMuxWith(t, token, flusher, nil)
}

// newTestMuxWithKeys is newTestMux with per-client keys enabled as well.
func newTestMuxWithKeys(t *testing.T, token string, store *keys.Store) *http.ServeMux {
	return newTestMuxWith(t, token, telemetry.NewFlusher("", ""), store)
}

// newTestMuxWith builds the mux with a given Flusher and key store.
func newTestMuxWith(t *testing.T, token string, flusher *telemetry.Flusher, store *keys.Store) *http.ServeMux {
	t.Helper()
	dir := t.TempDir()

	w := writer.New(dir, time.Hour, 1000)
	w.Add([]writer.TraceSpan{
		seedSpan("api", "acme", "trace-acme-1"),
		seedSpan("worker", "acme", "trace-acme-2"),
		seedSpan("api", "globex", "trace-globex-1"),
	})
	w.AddMetrics([]writer.MetricPoint{
		{MetricName: "cpu.util", MetricType: "gauge", Timestamp: time.Now().UnixMicro(),
			ValueDouble: 0.5, ResourceAttributes: `{"tenant.id":"acme"}`},
		{MetricName: "cpu.util", MetricType: "gauge", Timestamp: time.Now().UnixMicro(),
			ValueDouble: 0.9, ResourceAttributes: `{"tenant.id":"globex"}`},
	})
	w.AddLogs([]writer.LogRecord{
		{Timestamp: time.Now().UnixMicro(), ServiceName: "api", SeverityText: "ERROR",
			Body: "connection refused", Attributes: "{}", TraceID: "trace-acme-1",
			ResourceAttributes: `{"service.name":"api","tenant.id":"acme"}`},
		// A logs-only service: absent from traces, so it distinguishes the
		// logs-sourced services list from the traces-sourced one. No trace id
		// either — the record-outside-a-span case.
		{Timestamp: time.Now().UnixMicro(), ServiceName: "logsonly", SeverityText: "INFO",
			Body: "handled request", Attributes: "{}",
			ResourceAttributes: `{"service.name":"logsonly","tenant.id":"acme"}`},
		{Timestamp: time.Now().UnixMicro(), ServiceName: "api", SeverityText: "ERROR",
			Body: "globex-only failure", Attributes: "{}", TraceID: "trace-globex-1",
			ResourceAttributes: `{"service.name":"api","tenant.id":"globex"}`},
	})
	if err := w.Flush(); err != nil {
		t.Fatalf("seeding: %v", err)
	}

	engine, err := query.Open(dir)
	if err != nil {
		t.Fatalf("opening engine: %v", err)
	}
	t.Cleanup(func() { engine.Close() })

	mux := http.NewServeMux()
	h := NewHandlers(telemetry.NewCore(engine), flusher, token)
	h.SetKeys(store)
	h.Register(mux)
	return mux
}

func doReq(t *testing.T, mux *http.ServeMux, method, target, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// --- auth ---

func TestAuthRejectsMissingToken(t *testing.T) {
	mux := newTestMux(t, "secret")

	rec := doReq(t, mux, "GET", "/api/traces?tenant=acme", "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

func TestAuthRejectsWrongToken(t *testing.T) {
	mux := newTestMux(t, "secret")

	rec := doReq(t, mux, "GET", "/api/traces?tenant=acme", "wrong")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

func TestAuthAcceptsCorrectToken(t *testing.T) {
	mux := newTestMux(t, "secret")

	rec := doReq(t, mux, "GET", "/api/traces?tenant=acme", "secret")
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

func TestAuthDisabledWhenNoToken(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/traces?tenant=acme", "")
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 with auth disabled: %s", rec.Code, rec.Body.String())
	}
}

func TestAuthAcceptsBasicPassword(t *testing.T) {
	mux := newTestMux(t, "secret")

	req := httptest.NewRequest(http.MethodGet, "/api/tenants", nil)
	req.SetBasicAuth("ducktel", "secret")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("basic auth = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

func TestAuthRejectsWrongBasicPassword(t *testing.T) {
	mux := newTestMux(t, "secret")

	req := httptest.NewRequest(http.MethodGet, "/api/tenants", nil)
	req.SetBasicAuth("ducktel", "wrong")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong basic auth = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != httpauth.DashboardChallenge {
		t.Errorf("WWW-Authenticate = %q, want %q", got, httpauth.DashboardChallenge)
	}
}

func TestAuthChallengeWhenMissingToken(t *testing.T) {
	mux := newTestMux(t, "secret")

	rec := doReq(t, mux, "GET", "/api/tenants", "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != httpauth.DashboardChallenge {
		t.Errorf("WWW-Authenticate = %q, want %q", got, httpauth.DashboardChallenge)
	}
}

// --- input validation -> 400 ---

func TestMissingTenantIs400(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/traces", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestBadFilterFormatIs400(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/traces?tenant=acme&filter=noColon", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestUnknownAggregationIs400(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/metrics?tenant=acme&metric_name=cpu&aggregation=median", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// --- tenant isolation through the HTTP layer ---

func TestTenantIsolationThroughHTTP(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/traces?tenant=acme", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp rowsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if len(resp.Rows) != 2 {
		t.Errorf("acme got %d rows, want 2 (globex must not leak)", len(resp.Rows))
	}

	rec = doReq(t, mux, "GET", "/api/traces/trace-globex-1?tenant=acme", "")
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Rows) != 0 {
		t.Errorf("acme could read globex's trace via /api/traces/{id}: %d rows", len(resp.Rows))
	}
}

// --- /api/logs ---

func TestSearchLogsEndpoint(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/logs?tenant=acme&severity=error", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp rowsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if len(resp.Rows) != 1 {
		t.Errorf("severity=error returned %d rows, want 1 (the acme ERROR)", len(resp.Rows))
	}
	if resp.Rows[0]["service_name"] != "api" {
		t.Errorf("row has service %v", resp.Rows[0]["service_name"])
	}
}

func TestSearchLogsEndpointTenantScoped(t *testing.T) {
	mux := newTestMux(t, "")

	// acme must not see globex's ERROR, whatever other filters are absent.
	rec := doReq(t, mux, "GET", "/api/logs?tenant=acme", "")
	var resp rowsResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Rows) != 2 {
		t.Errorf("acme logs = %d rows, want 2 (globex leaked?)", len(resp.Rows))
	}
}

func TestSearchLogsEndpointMissingTenantIs400(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/logs", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// TestSearchLogsEndpointByTraceID covers the waterfall's query: all records
// of one trace, not windowed by the default 60 minutes.
func TestSearchLogsEndpointByTraceID(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/logs?tenant=acme&trace_id=trace-acme-1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp rowsResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Rows) != 1 {
		t.Fatalf("trace-acme-1 returned %d records, want 1", len(resp.Rows))
	}
	if resp.Rows[0]["trace_id"] != "trace-acme-1" {
		t.Errorf("row has trace %v", resp.Rows[0]["trace_id"])
	}

	// globex's trace must not resolve under acme.
	rec = doReq(t, mux, "GET", "/api/logs?tenant=acme&trace_id=trace-globex-1", "")
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Rows) != 0 {
		t.Errorf("acme read globex's trace logs: %d rows", len(resp.Rows))
	}
}

func TestListServicesSourceLogs(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/services?tenant=acme&source=logs", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp rowsResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	got := map[string]bool{}
	for _, r := range resp.Rows {
		got[r["service_name"].(string)] = true
	}
	if !got["api"] || !got["logsonly"] {
		t.Errorf("logs-sourced services = %v, want api and logsonly", resp.Rows)
	}
	if got["worker"] {
		t.Errorf("traces-only service leaked into the logs-sourced list: %v", resp.Rows)
	}

	// Default source stays traces (backwards compatible).
	rec = doReq(t, mux, "GET", "/api/services?tenant=acme", "")
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Rows) != 2 {
		t.Errorf("traces-sourced services = %d, want 2 (api, worker)", len(resp.Rows))
	}
}

func TestListServicesScopedToTenant(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/services?tenant=acme", "")
	var resp rowsResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Rows) != 2 {
		t.Errorf("acme services = %d, want 2 (api, worker)", len(resp.Rows))
	}
}

func TestListMetricNamesScopedToTenant(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/metric-names?tenant=acme", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp rowsResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Rows) != 1 || resp.Rows[0]["metric_name"] != "cpu.util" {
		t.Errorf("acme metric names = %v, want exactly [cpu.util]", resp.Rows)
	}
}

func TestListMetricNamesMissingTenantIs400(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/metric-names", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// TestEmptyResultSerializesAsArray pins the fix for a real dashboard
// regression: a query matching nothing used to serialize as "rows":null
// (Go's nil slice), and any client iterating the result crashed on it — the
// dashboard's first load silently died when the auto-selected tenant had no
// spans in the default window. An empty result must be [], never null.
func TestEmptyResultSerializesAsArray(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/traces?tenant=no-such-tenant", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp rowsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if resp.Rows == nil {
		t.Error(`empty result serialized as null; must be [] so clients can iterate without special-casing`)
	}
	if len(resp.Rows) != 0 {
		t.Errorf("expected 0 rows, got %d", len(resp.Rows))
	}
}

func TestListTenantsReturnsBoth(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/tenants", "")
	var resp rowsResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	got := map[string]bool{}
	for _, r := range resp.Rows {
		got[r["tenant"].(string)] = true
	}
	if !got["acme"] || !got["globex"] {
		t.Errorf("tenants = %v, want acme and globex", resp.Rows)
	}
}

// --- flush ---

func TestFlushNotConfiguredIs404(t *testing.T) {
	mux := newTestMux(t, "") // built with an empty (disabled) Flusher

	rec := doReq(t, mux, "POST", "/api/flush", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 when flush is not configured", rec.Code)
	}
}

func TestConfigReportsFlushDisabled(t *testing.T) {
	mux := newTestMux(t, "")

	rec := doReq(t, mux, "GET", "/api/config", "")
	var cfg map[string]bool
	json.Unmarshal(rec.Body.Bytes(), &cfg)
	if cfg["flush_enabled"] {
		t.Error("flush_enabled should be false when no Flusher URL is configured")
	}
}

// TestFlushProxiesWithReadToken checks the configured case end to end: the
// dashboard's POST /api/flush reaches the receiver's /flush with this server's
// own read token, exactly as the flush_buffer MCP tool does.
func TestFlushProxiesWithReadToken(t *testing.T) {
	var calls int
	var gotAuth, gotMethod string
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotAuth, gotMethod = r.Header.Get("Authorization"), r.Method
		w.Write([]byte(`{"status":"flushed"}`))
	}))
	defer receiver.Close()

	mux := newTestMuxWithFlusher(t, "secret", telemetry.NewFlusher(receiver.URL+"/flush", "secret"))

	if rec := doReq(t, mux, "POST", "/api/flush", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token: status = %d, want 401", rec.Code)
	}
	if rec := doReq(t, mux, "GET", "/api/flush", "secret"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status = %d, want 405", rec.Code)
	}
	if calls != 0 {
		t.Fatalf("receiver called %d times by rejected requests", calls)
	}

	rec := doReq(t, mux, "POST", "/api/flush", "secret")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if calls != 1 || gotMethod != http.MethodPost || gotAuth != "Bearer secret" {
		t.Errorf("receiver saw calls=%d method=%q auth=%q", calls, gotMethod, gotAuth)
	}

	rec = doReq(t, mux, "GET", "/api/config", "secret")
	var cfg map[string]bool
	json.Unmarshal(rec.Body.Bytes(), &cfg)
	if !cfg["flush_enabled"] {
		t.Error("flush_enabled should be true when a Flusher URL is configured")
	}
}

// TestFlushReceiverErrorIs500 surfaces a rejected flush instead of reporting
// success.
func TestFlushReceiverErrorIs500(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer receiver.Close()

	mux := newTestMuxWithFlusher(t, "", telemetry.NewFlusher(receiver.URL+"/flush", ""))
	if rec := doReq(t, mux, "POST", "/api/flush", ""); rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 when the receiver rejects the flush", rec.Code)
	}
}

// --- per-client keys ---

func newKeyedMux(t *testing.T) *http.ServeMux {
	t.Helper()
	path := t.TempDir() + "/keys.json"
	entries := []keys.Entry{
		{Name: "acme-reader", SHA256: keys.Hash("acme-key"), Scopes: []string{keys.ScopeRead}, Tenants: []string{"acme"}},
		{Name: "new-reader", SHA256: keys.Hash("new-key"), Scopes: []string{keys.ScopeRead}, Tenants: []string{"fresh"}},
		{Name: "admin", SHA256: keys.Hash("admin-key"), Scopes: []string{keys.ScopeRead, keys.ScopeFlush}, Tenants: []string{"*"}},
		{Name: "sender", SHA256: keys.Hash("ingest-key"), Scopes: []string{keys.ScopeIngest}, Tenants: []string{"acme"}},
	}
	data, _ := json.Marshal(entries)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := keys.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return newTestMuxWithKeys(t, "shared", store)
}

func tenantsOf(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	var resp rowsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad JSON: %v: %s", err, rec.Body.String())
	}
	var out []string
	for _, r := range resp.Rows {
		out = append(out, r["tenant"].(string))
	}
	return out
}

func TestKeyBoundToOneTenant(t *testing.T) {
	mux := newKeyedMux(t)

	// No tenant given: defaults to the key's own.
	rec := doReq(t, mux, "GET", "/api/traces", "acme-key")
	var resp rowsResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if rec.Code != http.StatusOK || len(resp.Rows) != 2 {
		t.Fatalf("default tenant: status %d rows %d: %s", rec.Code, len(resp.Rows), rec.Body.String())
	}

	// Another tenant: 403, on every tenant-scoped route.
	for _, path := range []string{
		"/api/traces?tenant=globex", "/api/traces/trace-globex-1?tenant=globex",
		"/api/logs?tenant=globex", "/api/metrics?tenant=globex&metric_name=cpu.util&aggregation=avg",
		"/api/services?tenant=globex", "/api/metric-names?tenant=globex",
		"/api/compare?tenant=globex", "/api/slow?tenant=globex", "/api/traces/trace-globex-1/summary?tenant=globex",
	} {
		if rec := doReq(t, mux, "GET", path, "acme-key"); rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", path, rec.Code)
		}
	}

	// The picker only shows the key's tenant.
	if got := tenantsOf(t, doReq(t, mux, "GET", "/api/tenants", "acme-key")); len(got) != 1 || got[0] != "acme" {
		t.Errorf("tenants for acme key = %v", got)
	}
	// A tenant with no data yet still shows up for its own key.
	if got := tenantsOf(t, doReq(t, mux, "GET", "/api/tenants", "new-key")); len(got) != 1 || got[0] != "fresh" {
		t.Errorf("tenants for fresh key = %v", got)
	}
}

func TestKeyScopesOnAPI(t *testing.T) {
	mux := newKeyedMux(t)
	if rec := doReq(t, mux, "GET", "/api/traces?tenant=acme", "ingest-key"); rec.Code != http.StatusUnauthorized {
		t.Errorf("ingest key read the API: %d", rec.Code)
	}
	if got := tenantsOf(t, doReq(t, mux, "GET", "/api/tenants", "admin-key")); len(got) != 2 {
		t.Errorf("* key tenants = %v, want both", got)
	}
	if rec := doReq(t, mux, "GET", "/api/traces?tenant=globex", "admin-key"); rec.Code != http.StatusOK {
		t.Errorf("* key on globex: %d", rec.Code)
	}
	// Shared token: unchanged behaviour, tenant still required.
	if rec := doReq(t, mux, "GET", "/api/traces", "shared"); rec.Code != http.StatusBadRequest {
		t.Errorf("shared token without tenant: %d, want 400", rec.Code)
	}
	if got := tenantsOf(t, doReq(t, mux, "GET", "/api/tenants", "shared")); len(got) != 2 {
		t.Errorf("shared token tenants = %v, want both", got)
	}
}

func TestConfigHidesFlushWithoutScope(t *testing.T) {
	mux := newKeyedMux(t)
	rec := doReq(t, mux, "GET", "/api/config", "acme-key")
	if !strings.Contains(rec.Body.String(), `"flush_enabled":false`) {
		t.Errorf("config for read-only key: %s", rec.Body.String())
	}
}

// TestMetricsMissingParamsListsThem: a 400 that names every parameter, so a
// REST caller does not have to read the SPA to find out what is required.
func TestMetricsMissingParamsListsThem(t *testing.T) {
	mux := newTestMux(t, "")
	for _, target := range []string{"/api/metrics?tenant=acme", "/api/metrics?tenant=acme&metric_name=cpu.util"} {
		rec := doReq(t, mux, "GET", target, "")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", target, rec.Code)
		}
		for _, want := range []string{"metric_name", "aggregation", "since_minutes", "group_by", "filter=key:value", "p95"} {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s: body %q does not mention %s", target, rec.Body.String(), want)
			}
		}
	}
}

func TestRangeParams(t *testing.T) {
	mux := newTestMux(t, "")
	for target, want := range map[string]int{
		"/api/traces?tenant=acme&min_ms=abc":                                                      http.StatusBadRequest,
		"/api/traces?tenant=acme&min_ms=5&max_ms=1":                                               http.StatusBadRequest,
		"/api/traces?tenant=acme&min_ms=0&max_ms=1e6":                                             http.StatusOK,
		"/api/metrics?tenant=acme&metric_name=cpu.util&aggregation=exemplars&max_value=x":         http.StatusBadRequest,
		"/api/metrics?tenant=acme&metric_name=cpu.util&aggregation=exemplars&min_value=1&limit=5": http.StatusOK,
	} {
		if rec := doReq(t, mux, "GET", target, ""); rec.Code != want {
			t.Errorf("%s: status = %d, want %d (%s)", target, rec.Code, want, rec.Body.String())
		}
	}
}
