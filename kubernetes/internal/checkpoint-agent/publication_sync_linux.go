package checkpointagent

import (
	"os"
	"path/filepath"
)

// Persist the renamed record and any newly created parent directory entries
// before returning permission to perform a runtime/publication side effect.
func syncPublicationDirectories(path string) error {
	for {
		directory, err := os.Open(path)
		if err != nil {
			return err
		}
		syncErr, closeErr := directory.Sync(), directory.Close()
		if syncErr != nil {
			return syncErr
		}
		if closeErr != nil {
			return closeErr
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}
