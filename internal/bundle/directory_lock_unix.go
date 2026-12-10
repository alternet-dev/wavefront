//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package bundle

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func lockDirectory(dir string, edit bool) (func(), error) {
	return lockUnixDirectory(dir, edit, unix.Flock)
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
	for {
		err := flock(fd, mode)
		if err == nil {
			return func() { _ = unix.Close(fd) }, nil
		}
		if !errors.Is(err, unix.EINTR) {
			_ = unix.Close(fd)
			if !edit || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) ||
				errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EBADF) {
				return lockDirectoryWithMkdir(dir, edit)
			}
			return nil, fmt.Errorf("flock: %w", err)
		}
	}
}
