package bundlegen

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func exchangeLayers(root *os.Root, staged, live string) error {
	return renameDarwin(root, staged, live, unix.RENAME_SWAP)
}

func installNewResolution(root *os.Root, staged string) error {
	err := renameDarwin(root, staged, resolutionName, unix.RENAME_EXCL)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
		return root.Link(staged, resolutionName)
	}
	return err
}

func renameDarwin(root *os.Root, staged, live string, flags uint32) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	return unix.RenameatxNp(fd, staged, fd, live, flags)
}
