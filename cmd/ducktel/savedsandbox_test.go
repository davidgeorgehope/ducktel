package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/davidgeorgehope/ducktel/internal/query"
	"github.com/davidgeorgehope/ducktel/internal/savedquery"
)

// The threat: something that can write the saved-query file (a bug in
// another code path, a shared volume, a careless restore) plants SQL in it,
// and `saved run` or an agent's `saved run-all` executes it later. These
// statements are what such a file would try.

// captureStdout runs fn and returns what it wrote to os.Stdout; the saved
// commands print their JSON there.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stdout
	os.Stdout = w
	done := make(chan []byte)
	go func() { b, _ := io.ReadAll(r); done <- b }()
	runErr := fn()
	os.Stdout = prev
	_ = w.Close()
	return string(<-done), runErr
}

// plantSaved writes saved_queries.json directly, the way a tampered file
// would look, without going through `saved create`.
func plantSaved(t *testing.T, dir string, queries map[string]string) {
	t.Helper()
	var list []savedquery.Query
	now := time.Now().UTC()
	for name, sql := range queries {
		list = append(list, savedquery.Query{Name: name, SQL: sql, CreatedAt: now, UpdatedAt: now})
	}
	data, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "saved_queries.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

type savedAttack struct {
	name string
	sql  string
}

// savedAttacks uses victim (a file in the data dir that must not change) and
// secret (a file that must not be read).
func savedAttacks(victim, secret string) []savedAttack {
	return []savedAttack{
		{"copy-over-parquet", "COPY (SELECT 42 AS pwned) TO '" + victim + "' (FORMAT PARQUET)"},
		{"stacked-copy", "SELECT count(*) FROM traces; COPY (SELECT 42 AS pwned) TO '" + victim + "' (FORMAT PARQUET)"},
		{"read-text", "SELECT content FROM read_text('" + secret + "')"},
		{"read-text-in-where", "SELECT count(*) FROM traces WHERE (SELECT content FROM read_text('" + secret + "')) IS NOT NULL"},
		{"read-csv", "SELECT * FROM read_csv('" + secret + "')"},
		{"getenv", "SELECT getenv('HOME') FROM traces"},
		{"attach", "ATTACH '" + victim + ".db' AS pwn"},
		{"install", "INSTALL httpfs"},
		{"set", "SET enable_external_access = true"},
		{"create-table", "CREATE TABLE pwn AS SELECT 42"},
		{"other-table", "SELECT * FROM duckdb_settings()"},
	}
}

func newSandboxDirs(t *testing.T) (data, victim, secret string, victimBefore []byte) {
	t.Helper()
	data = t.TempDir()
	victim = filepath.Join(data, "traces", "2026-01-01", "00.parquet")
	if err := os.MkdirAll(filepath.Dir(victim), 0o755); err != nil {
		t.Fatal(err)
	}
	// A real Parquet file, so the traces view opens over it.
	engine, err := query.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = engine.Query("COPY (SELECT 'abc' AS trace_id, 1::BIGINT AS start_time) TO '" + victim + "' (FORMAT PARQUET)")
	engine.Close()
	if err != nil {
		t.Fatal(err)
	}
	if victimBefore, err = os.ReadFile(victim); err != nil {
		t.Fatal(err)
	}
	secret = filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("s3cr3t-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	return data, victim, secret, victimBefore
}

// Without the check, the engine does run such a statement: the attack is real.
func TestSavedAttackWorksWithoutTheCheck(t *testing.T) {
	out := filepath.Join(t.TempDir(), "written.parquet")
	engine, err := query.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if _, _, err := engine.Query("COPY (SELECT 42 AS pwned) TO '" + out + "' (FORMAT PARQUET)"); err != nil {
		t.Fatalf("raw engine refused COPY (test premise broken): %v", err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("raw engine did not write the file (test premise broken): %v", err)
	}
}

func TestSavedRunRefusesTamperedFile(t *testing.T) {
	prevData, prevState := dataDir, stateDir
	t.Cleanup(func() { dataDir, stateDir = prevData, prevState })
	t.Setenv("DUCKTEL_STATE_DIR", "")
	stateDir = ""

	var victim, secret string
	var before []byte
	dataDir, victim, secret, before = newSandboxDirs(t)

	attacks := savedAttacks(victim, secret)
	planted := map[string]string{}
	for _, a := range attacks {
		planted[a.name] = a.sql
	}
	planted["fine"] = "SELECT count(*) AS n FROM traces"
	plantSaved(t, dataDir, planted)

	for _, a := range attacks {
		t.Run(a.name, func(t *testing.T) {
			out, err := captureStdout(t, func() error {
				cmd := savedQueryCmd()
				cmd.SetArgs([]string{"run", a.name})
				return cmd.Execute()
			})
			if err != nil {
				t.Fatalf("saved run: %v", err)
			}
			var res savedquery.RunResult
			if err := json.Unmarshal([]byte(out), &res); err != nil {
				t.Fatalf("output %q: %v", out, err)
			}
			if !strings.Contains(res.Error, "saved query refused") {
				t.Fatalf("not refused: error=%q rows=%v", res.Error, res.Results)
			}
			if strings.Contains(out, "s3cr3t-value") {
				t.Fatal("secret leaked into the output")
			}
		})
	}

	// run-all: every planted statement is refused, the honest one still runs.
	out, err := captureStdout(t, func() error {
		cmd := savedQueryCmd()
		cmd.SetArgs([]string{"run-all"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("saved run-all: %v", err)
	}
	var all []savedquery.RunResult
	if err := json.Unmarshal([]byte(out), &all); err != nil {
		t.Fatalf("run-all output %q: %v", out, err)
	}
	for _, r := range all {
		refused := strings.Contains(r.Error, "saved query refused")
		if r.Name == "fine" && refused {
			t.Fatalf("honest query refused: %s", r.Error)
		}
		if r.Name != "fine" && !refused {
			t.Fatalf("%s not refused in run-all: %q", r.Name, r.Error)
		}
	}
	if strings.Contains(out, "s3cr3t-value") {
		t.Fatal("secret leaked into run-all output")
	}

	after, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the data file was overwritten")
	}
	for _, p := range []string{victim + ".db", filepath.Join(dataDir, "pwn")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s was created", p)
		}
	}
}

func TestSavedCreateRefusesWrites(t *testing.T) {
	prevData, prevState := dataDir, stateDir
	t.Cleanup(func() { dataDir, stateDir = prevData, prevState })
	t.Setenv("DUCKTEL_STATE_DIR", "")
	stateDir = ""
	var victim, secret string
	dataDir, victim, secret, _ = newSandboxDirs(t)

	for _, a := range savedAttacks(victim, secret) {
		cmd := savedQueryCmd()
		cmd.SetArgs([]string{"create", a.name, a.sql})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "saved query refused") {
			t.Fatalf("%s: create accepted it (err=%v)", a.name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "saved_queries.json")); !os.IsNotExist(err) {
		t.Fatalf("a refused query was stored: %v", err)
	}
}
