package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func lockDirectory(dir string, edit bool) (func(), error) {
	state := filepath.Join(dir, directoryEditLock)
	var flags uint32
	var f *os.File
	var err error
	if edit {
		if err := createLockState(dir, state); err != nil {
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
	return lockWindowsFile(f, flags)
}

func lockDirectoryForRead(root *os.Root) (func(), error) {
	f, err := root.Open(filepath.Join(directoryEditLock, "lock"))
	if errors.Is(err, fs.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	return lockWindowsFile(f, 0)
}

func lockWindowsFile(f *os.File, flags uint32) (func(), error) {
	var offset windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &offset); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
