//go:build linux

package bundlegen

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func exchangeLayers(root *os.Root, staged, live string) error {
	return renameLinux(root, staged, live, unix.RENAME_EXCHANGE)
}

func installNewResolution(root *os.Root, staged string) error {
	err := renameLinux(root, staged, resolutionName, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
		return root.Link(staged, resolutionName)
	}
	return err
}

func renameLinux(root *os.Root, staged, live string, flags uint) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	return unix.Renameat2(fd, staged, fd, live, flags)
}
