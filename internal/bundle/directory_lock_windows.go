package bundle

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func lockDirectory(dir string, edit bool) (func(), error) {
	if !edit {
		// Directory handles do not support byte-range locks. Read-only
		// loads cannot create the file used to serialize writers.
		return func() {}, nil
	}
	f, err := os.OpenFile(filepath.Join(dir, TemporaryEntryPrefix+"lock"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	var offset windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &offset); err != nil {
		_ = f.Close()
		return nil, err
	}
	// Keep the lock file so concurrent writers always lock the same file.
	return func() { _ = f.Close() }, nil
}
