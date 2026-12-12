package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

type windowsFileLock func(windows.Handle, uint32, uint32, uint32, uint32, *windows.Overlapped) error

func lockDirectoryForWrite(root *os.Root) (func(), error) {
	return lockWindowsDirectoryForWrite(root, windows.LockFileEx)
}

func lockWindowsDirectoryForWrite(root *os.Root, lock windowsFileLock) (func(), error) {
	if err := createLockState(root, directoryEditLock); err != nil {
		return nil, err
	}
	f, err := root.OpenFile(filepath.Join(directoryEditLock, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	unlock, err := lockWindowsFile(f, windows.LOCKFILE_EXCLUSIVE_LOCK, lock)
	if unsupportedWindowsLock(err) {
		return lockDirectoryWithMkdir(root)
	}
	return unlock, err
}

func lockDirectoryForRead(root *os.Root) (func(), error) {
	return lockWindowsDirectoryForRead(root, windows.LockFileEx)
}

func lockWindowsDirectoryForRead(root *os.Root, lock windowsFileLock) (func(), error) {
	f, err := root.Open(filepath.Join(directoryEditLock, "lock"))
	if errors.Is(err, fs.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	unlock, err := lockWindowsFile(f, 0, lock)
	if unsupportedWindowsLock(err) {
		// readDirectory still checks the portable generation using this root.
		return func() {}, nil
	}
	return unlock, err
}

func unsupportedWindowsLock(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_CALL_NOT_IMPLEMENTED)
}

func lockWindowsFile(f *os.File, flags uint32, lock windowsFileLock) (func(), error) {
	var offset windows.Overlapped
	if err := lock(windows.Handle(f.Fd()), flags, 0, 1, 0, &offset); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
