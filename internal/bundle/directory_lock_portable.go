package bundle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const directoryEditLock = TemporaryEntryPrefix + "edit-lock"

// lockDirectoryWithMkdir lets writers coordinate on filesystems that support
// directory creation and renames but lack advisory file locks.
func lockDirectoryWithMkdir(dir string, edit bool) (func(), error) {
	if !edit {
		return func() {}, nil
	}
	lock := filepath.Join(dir, directoryEditLock)
	if err := os.Mkdir(lock, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("bundle edit lock %s already exists: %w", lock, err)
		}
		return nil, err
	}
	return func() { _ = os.Remove(lock) }, nil
}
