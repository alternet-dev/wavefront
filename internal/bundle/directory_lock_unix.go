//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package bundle

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func lockDirectory(dir string, edit bool) (func(), error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	mode := unix.LOCK_SH
	if edit {
		mode = unix.LOCK_EX
	}
	for {
		err := unix.Flock(fd, mode)
		if err == nil {
			return func() { _ = unix.Close(fd) }, nil
		}
		if !errors.Is(err, unix.EINTR) {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("flock: %w", err)
		}
	}
}
