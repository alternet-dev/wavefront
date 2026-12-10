//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package bundle

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func lockDirectory(dir string, edit bool) (func(), error) {
	return lockUnixDirectory(dir, edit, unix.Flock)
}

func lockDirectoryForRead(root *os.Root) (func(), error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	if err := flockDirectory(int(f.Fd()), unix.LOCK_SH, unix.Flock); err != nil {
		_ = f.Close()
		// The portable generation checks still cover overlapping edits.
		return func() {}, nil
	}
	return func() { _ = f.Close() }, nil
}

func lockUnixDirectory(dir string, edit bool, flock func(int, int) error) (func(), error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if !edit {
			return func() {}, nil
		}
		return nil, err
	}
	mode := unix.LOCK_SH
	if edit {
		mode = unix.LOCK_EX
	}
	err = flockDirectory(fd, mode, flock)
	if err == nil {
		return func() { _ = unix.Close(fd) }, nil
	}
	_ = unix.Close(fd)
	if !edit || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EBADF) {
		return lockDirectoryWithMkdir(dir, edit)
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
