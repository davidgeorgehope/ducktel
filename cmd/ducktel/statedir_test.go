package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func runSaved(t *testing.T, args ...string) {
	t.Helper()
	cmd := savedQueryCmd()
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("saved %v: %v", args, err)
	}
}

func TestSavedStateDirFlagAndEnv(t *testing.T) {
	prevData, prevState := dataDir, stateDir
	t.Cleanup(func() { dataDir, stateDir = prevData, prevState })
	dataDir = t.TempDir()
	stateDir = ""

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	envDir := t.TempDir()
	t.Setenv("DUCKTEL_STATE_DIR", envDir)
	runSaved(t, "create", "q1", "SELECT count(*) FROM traces")
	if !exists(filepath.Join(envDir, "saved_queries.json")) {
		t.Fatal("DUCKTEL_STATE_DIR not used")
	}

	flagDir := t.TempDir()
	runSaved(t, "create", "q2", "SELECT count(*) FROM traces", "--state-dir", flagDir)
	if !exists(filepath.Join(flagDir, "saved_queries.json")) {
		t.Fatal("--state-dir did not win over DUCKTEL_STATE_DIR")
	}

	t.Setenv("DUCKTEL_STATE_DIR", "")
	stateDir = ""
	runSaved(t, "create", "q3", "SELECT count(*) FROM traces")
	if !exists(filepath.Join(dataDir, "saved_queries.json")) {
		t.Fatal("no state dir must keep the data dir")
	}
}
