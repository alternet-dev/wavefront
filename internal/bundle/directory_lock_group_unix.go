//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package bundle

import (
	"io/fs"
	"os"
	"syscall"
)

func matchLockGroup(lock string, root fs.FileInfo) error {
	// When the group has additional access, it must be the bundle's group.
	mode := root.Mode().Perm()
	groupAccess, otherAccess := (mode>>3)&7, mode&7
	if groupAccess&^otherAccess == 0 {
		return nil
	}
	info, err := os.Lstat(lock)
	if err != nil {
		return err
	}
	group := root.Sys().(*syscall.Stat_t).Gid
	if info.Sys().(*syscall.Stat_t).Gid == group {
		return nil
	}
	return os.Lchown(lock, -1, int(group))
}
