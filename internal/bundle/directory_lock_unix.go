//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package bundle

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func lockDirectoryForWrite(root *os.Root) (func(), error) {
	return lockUnixDirectory(root, true, unix.Flock)
}

func lockDirectoryForRead(root *os.Root) (func(), error) {
	return lockUnixDirectory(root, false, unix.Flock)
}

func lockUnixDirectory(root *os.Root, edit bool, flock func(int, int) error) (func(), error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	mode := unix.LOCK_SH
	if edit {
		mode = unix.LOCK_EX
	}
	err = flockDirectory(int(f.Fd()), mode, flock)
	if err == nil {
		return func() { _ = f.Close() }, nil
	}
	_ = f.Close()
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EBADF) {
		if edit {
			return lockDirectoryWithMkdir(root)
		}
		return func() {}, nil
	}
	return nil, fmt.Errorf("flock: %w", err)
}

func flockDirectory(fd, mode int, flock func(int, int) error) error {
	for {
		if err := flock(fd, mode); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
