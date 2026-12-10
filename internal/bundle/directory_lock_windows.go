package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func lockDirectory(dir string, edit bool) (func(), error) {
	state, exists, err := portableLockPath(dir)
	if err != nil {
		return nil, err
	}
	var flags uint32
	var f *os.File
	if edit {
		if err := createLockState(state, exists); err != nil {
			return nil, err
		}
		f, err = os.OpenFile(filepath.Join(state, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
		flags = windows.LOCKFILE_EXCLUSIVE_LOCK
	} else {
		f, err = os.Open(filepath.Join(state, "lock"))
		if errors.Is(err, fs.ErrNotExist) {
			return func() {}, nil
		}
	}
	if err != nil {
		return nil, err
	}
	var offset windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &offset); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
