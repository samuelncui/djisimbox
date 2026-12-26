// Package atomicfile replaces small private files so that a crash or a power cut leaves
// either the old content or the new, never a part of it.
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// Write replaces path with data, readable and writable by its owner alone. uid and gid own the
// new file; -1 keeps the process's own. The process must be able to create files in path's directory.
func Write(path string, data []byte, uid, gid int) error {
	// Stage next to the target so rename stays on one filesystem.
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	staged := file.Name()
	defer os.Remove(staged)
	defer file.Close()

	// Make the staged file private and give it its owner before it becomes visible.
	if err := file.Chmod(0600); err != nil {
		return fmt.Errorf("set file mode: %w", err)
	}
	if uid >= 0 || gid >= 0 {
		if err := file.Chown(uid, gid); err != nil {
			return fmt.Errorf("set file owner: %w", err)
		}
	}
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}

	// Publish the complete file.
	if err := os.Rename(staged, path); err != nil {
		return fmt.Errorf("replace file: %w", err)
	}
	return nil
}
