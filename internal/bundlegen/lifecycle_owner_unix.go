//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package bundlegen

import (
	"io/fs"
	"os"
	"syscall"
)

func sameOwner(a, b fs.FileInfo) bool {
	first, second := a.Sys().(*syscall.Stat_t), b.Sys().(*syscall.Stat_t)
	return first.Uid == second.Uid && first.Gid == second.Gid
}

func preserveOwner(file *os.File, original fs.FileInfo) error {
	staged, err := file.Stat()
	if err != nil {
		return err
	}
	if sameOwner(staged, original) {
		return nil
	}
	owner := original.Sys().(*syscall.Stat_t)
	return file.Chown(int(owner.Uid), int(owner.Gid))
}
