package savedquery

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestStatePathEmptyStateDirKeepsDataDir(t *testing.T) {
	data := t.TempDir()
	path, legacy := statePath("", data, "x.json")
	if path != filepath.Join(data, "x.json") || legacy != "" {
		t.Fatalf("got path=%q legacy=%q", path, legacy)
	}
	path, legacy = statePath(data+"/.", data, "x.json")
	if path != filepath.Join(data, "x.json") || legacy != "" {
		t.Fatalf("same dir spelled differently: path=%q legacy=%q", path, legacy)
	}
}

// The safe deployment: telemetry read-only, saved queries in their own
// writable directory. Saving must work and write nothing into the data dir.
func TestMCPStoreSavesWithReadOnlyDataDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	data, state := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "keep.parquet"), []byte("PAR1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(data, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(data, 0o755) })

	store := NewMCPStore(state, data)
	q := MCPSavedQuery{Tenant: "acme", Name: "errors", Tool: "span_search", Arguments: json.RawMessage(`{}`)}
	if err := store.Save(q); err != nil {
		t.Fatalf("save with read-only data dir: %v", err)
	}
	if got := listDir(t, data); len(got) != 1 || got[0] != "keep.parquet" {
		t.Fatalf("data dir changed: %v", got)
	}
	if got := listDir(t, state); len(got) != 1 || got[0] != "mcp_saved_queries.json" {
		t.Fatalf("state dir: %v", got)
	}

	// Without a state dir the same save fails: that is the case the flag fixes.
	if err := NewMCPStore("", data).Save(q); err == nil {
		t.Fatal("save into a read-only data dir succeeded")
	}
}

// Queries saved before --state-dir was set stay visible, the first save
// writes the state dir, and the old file is left as it was.
func TestMCPStoreReadsLegacyUntilFirstSave(t *testing.T) {
	data, state := t.TempDir(), t.TempDir()
	old := NewMCPStore("", data)
	if err := old.Save(MCPSavedQuery{Tenant: "acme", Name: "old", Tool: "span_search", Arguments: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	legacyBytes, err := os.ReadFile(filepath.Join(data, "mcp_saved_queries.json"))
	if err != nil {
		t.Fatal(err)
	}

	store := NewMCPStore(state, data)
	if _, err := store.Get("acme", "old"); err != nil {
		t.Fatalf("legacy query not visible: %v", err)
	}
	if err := store.Save(MCPSavedQuery{Tenant: "acme", Name: "new", Tool: "log_search", Arguments: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	names, err := store.Names("acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 || names[0] != "new" || names[1] != "old" {
		t.Fatalf("names after first save: %v", names)
	}
	if _, err := os.Stat(filepath.Join(state, "mcp_saved_queries.json")); err != nil {
		t.Fatalf("first save did not write the state dir: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(data, "mcp_saved_queries.json"))
	if err != nil || string(after) != string(legacyBytes) {
		t.Fatalf("legacy file changed or removed: err=%v", err)
	}
}

func TestStoreReadsLegacyUntilFirstSave(t *testing.T) {
	data, state := t.TempDir(), t.TempDir()
	if err := NewStore("", data).Save(Query{Name: "old", SQL: "SELECT 1"}); err != nil {
		t.Fatal(err)
	}
	store := NewStore(state, data)
	if _, err := store.Get("old"); err != nil {
		t.Fatalf("legacy query not visible: %v", err)
	}
	if err := store.Delete("old"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get("old"); err == nil {
		t.Fatal("deleted query came back from the legacy file")
	}
	if _, err := os.Stat(filepath.Join(data, "saved_queries.json")); err != nil {
		t.Fatalf("legacy file removed: %v", err)
	}
}

// A query name is data, never a path: a name that looks like one must not
// create or touch any file outside the state file.
func TestSavedQueryNameIsNeverAPath(t *testing.T) {
	root := t.TempDir()
	data, state := filepath.Join(root, "data"), filepath.Join(root, "state")
	for _, d := range []string{data, state} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	names := []string{"../escape", "../../etc/passwd", "/abs/path", "a/b", "..", "mcp_saved_queries.json"}

	mcp := NewMCPStore(state, data)
	sql := NewStore(state, data)
	for _, n := range names {
		if err := mcp.Save(MCPSavedQuery{Tenant: "../t", Name: n, Tool: "span_search", Arguments: json.RawMessage(`{}`)}); err != nil {
			t.Fatalf("mcp save %q: %v", n, err)
		}
		if err := sql.Save(Query{Name: n, SQL: "SELECT 1"}); err != nil {
			t.Fatalf("sql save %q: %v", n, err)
		}
	}
	if got := listDir(t, root); len(got) != 2 {
		t.Fatalf("root: %v", got)
	}
	if got := listDir(t, data); len(got) != 0 {
		t.Fatalf("data dir: %v", got)
	}
	if got := listDir(t, state); len(got) != 2 || got[0] != "mcp_saved_queries.json" || got[1] != "saved_queries.json" {
		t.Fatalf("state dir: %v", got)
	}
	got, err := mcp.Names("../t")
	if err != nil || len(got) != len(names) {
		t.Fatalf("names: %v err=%v", got, err)
	}
}
