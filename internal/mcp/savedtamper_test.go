package mcp

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/davidgeorgehope/ducktel/internal/savedquery"
)

// A planted mcp_saved_queries.json entry must not get more out of
// run_saved_query than the caller could get by calling the tool directly:
// only allowlisted tools, the caller's tenant, and sql_query's own sandbox.
func TestRunSavedQueryTamperedFile(t *testing.T) {
	state := t.TempDir()
	var data string
	s := newTestServerWith(t, func(srv *Server) {
		data = srv.dataDir
		srv.SetStateDir(state)
	})

	victim := filepath.Join(data, "victim.parquet")
	before := []byte("must stay exactly these bytes")
	if err := os.WriteFile(victim, before, 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("s3cr3t-value"), 0o600); err != nil {
		t.Fatal(err)
	}

	type entry struct{ name, tool, args string }
	planted := []entry{
		{"copy", "sql_query", `{"tenant":"acme","sql":"COPY (SELECT 42) TO '` + victim + `' (FORMAT PARQUET)"}`},
		{"stacked", "sql_query", `{"tenant":"acme","sql":"SELECT count(*) FROM spans; COPY (SELECT 42) TO '` + victim + `' (FORMAT PARQUET)"}`},
		{"read-text", "sql_query", `{"tenant":"acme","sql":"SELECT content FROM read_text('` + secret + `')"}`},
		{"raw-traces", "sql_query", `{"tenant":"acme","sql":"SELECT * FROM traces"}`},
		{"not-savable", "flush_buffer", `{}`},
		{"unknown-tool", "shell", `{"cmd":"id"}`},
	}
	now := time.Now().UTC()
	var list []savedquery.MCPSavedQuery
	for _, e := range planted {
		list = append(list, savedquery.MCPSavedQuery{
			Tenant: "acme", Name: e.name, Tool: e.tool,
			Arguments: json.RawMessage(e.args), CreatedAt: now, UpdatedAt: now,
		})
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "mcp_saved_queries.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	for _, e := range planted {
		body, isErr := call(t, s, "run_saved_query", map[string]any{"tenant": "acme", "name": e.name})
		if !isErr {
			t.Fatalf("%s: ran: %s", e.name, body)
		}
		if strings.Contains(body, "s3cr3t-value") {
			t.Fatalf("%s: secret leaked: %s", e.name, body)
		}
	}
	after, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the data file was overwritten")
	}
}
