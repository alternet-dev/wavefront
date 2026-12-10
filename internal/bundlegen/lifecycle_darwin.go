package bundlegen

import "golang.org/x/sys/unix"

func exchangeLayers(staged, live string) error {
	return unix.RenamexNp(staged, live, unix.RENAME_SWAP)
}
