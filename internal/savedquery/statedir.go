package savedquery

import (
	"errors"
	"os"
	"path/filepath"
)

// statePath places one state file. Saved queries are state: small, made by
// people and agents, and kept until deleted. Telemetry in the data directory
// is large and expires. A separate state directory lets a deployment mount
// the data directory read-only where queries are saved, so a bug in the
// saved-query store cannot reach Parquet files.
//
// An empty stateDir keeps the file in dataDir. When the two differ, legacy is
// the old location in dataDir: it is read until the first write creates the
// file in stateDir. Nothing is moved or deleted.
func statePath(stateDir, dataDir, name string) (path, legacy string) {
	if stateDir == "" || sameDir(stateDir, dataDir) {
		return filepath.Join(dataDir, name), ""
	}
	return filepath.Join(stateDir, name), filepath.Join(dataDir, name)
}

func sameDir(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return aa == bb
}

// readState reads path, or legacy when path does not exist yet. Neither file
// existing returns nil data and no error.
func readState(path, legacy string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil || !errors.Is(err, os.ErrNotExist) || legacy == "" {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return data, err
	}
	data, err = os.ReadFile(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}
