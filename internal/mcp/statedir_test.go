package mcp

import (
	"os"
	"path/filepath"
	"testing"
)

// save_query writes the state dir, never the data dir, once SetStateDir is set.
func TestSaveQueryWritesStateDir(t *testing.T) {
	state := t.TempDir()
	var data string
	s := newTestServerWith(t, func(srv *Server) {
		data = srv.dataDir
		srv.SetStateDir(state)
	})
	body, isErr := call(t, s, "save_query", map[string]any{
		"tenant": "acme", "name": "workers", "tool": "span_search",
		"arguments": map[string]any{"tenant": "acme", "service_name": "worker"},
	})
	if isErr {
		t.Fatalf("save_query: %s", body)
	}
	if _, err := os.Stat(filepath.Join(state, "mcp_saved_queries.json")); err != nil {
		t.Fatalf("state dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, "mcp_saved_queries.json")); !os.IsNotExist(err) {
		t.Fatalf("data dir got the saved-query file: err=%v", err)
	}
	if names := listSavedNames(t, s, "acme"); len(names) != 1 || names[0] != "workers" {
		t.Fatalf("names = %v", names)
	}
}
