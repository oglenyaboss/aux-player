package automix

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const maxOwnerBytes = 256

// CleanupStale removes unowned automix workspaces without touching live jobs.
// It is a no-op on platforms without validated process ownership.
func CleanupStale(tempRoot string) error {
	if !workerSupported {
		return nil
	}
	if tempRoot == "" {
		tempRoot = os.TempDir()
	}
	entries, err := os.ReadDir(tempRoot)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasPrefix(entry.Name(), "aux-automix-") {
			continue
		}
		dir := filepath.Join(tempRoot, entry.Name())
		raw, err := readBoundedRegular(filepath.Join(dir, "owner.json"), maxOwnerBytes)
		if err != nil {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var owner processOwner
		if err := dec.Decode(&owner); err != nil || owner.PID <= 0 || owner.Start == 0 || processAlive(owner) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
