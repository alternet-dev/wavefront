//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package bundle

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// Open each component relative to a pinned descriptor and refuse symlinks.
// O_NONBLOCK lets the caller check the type even if a FIFO has no writer.
func openSnapshotEntry(root *os.Root, name string) (*os.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	file, err := root.Open(".")
	if err != nil || name == "." {
		return file, err
	}
	for remaining := name; ; {
		base, rest, hasChild := strings.Cut(remaining, "/")
		flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
		if hasChild {
			flags |= unix.O_DIRECTORY
		}
		var fd int
		for {
			fd, err = unix.Openat(int(file.Fd()), base, flags, 0)
			if !errors.Is(err, unix.EINTR) {
				break
			}
		}
		file.Close()
		if err != nil {
			return nil, &fs.PathError{Op: "open", Path: name, Err: err}
		}
		file = os.NewFile(uintptr(fd), base)
		if !hasChild {
			return file, nil
		}
		remaining = rest
	}
}
