package automix

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type ownerInfo struct {
	PID int `json:"pid"`
}

// CleanupStale removes unowned automix workspaces without touching live jobs.
func CleanupStale(tempRoot string) error {
	if tempRoot == "" {
		tempRoot = os.TempDir()
	}
	entries, err := os.ReadDir(tempRoot)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "aux-automix-") {
			continue
		}
		dir := filepath.Join(tempRoot, entry.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "owner.json")) //nolint:gosec // scanned private workspace
		if err != nil {
			continue
		}
		var owner ownerInfo
		if err := json.Unmarshal(raw, &owner); err != nil || processAlive(owner.PID) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
