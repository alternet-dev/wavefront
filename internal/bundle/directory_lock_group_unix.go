//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package bundle

import (
	"io/fs"
	"os"
	"syscall"
)

func matchLockGroup(root *os.Root, lock string, rootInfo fs.FileInfo) error {
	// When the group has additional access, it must be the bundle's group.
	mode := rootInfo.Mode().Perm()
	groupAccess, otherAccess := (mode>>3)&7, mode&7
	if groupAccess&^otherAccess == 0 {
		return nil
	}
	info, err := root.Lstat(lock)
	if err != nil {
		return err
	}
	group := rootInfo.Sys().(*syscall.Stat_t).Gid
	if info.Sys().(*syscall.Stat_t).Gid == group {
		return nil
	}
	return root.Lchown(lock, -1, int(group))
}
