//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package bundlegen

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"syscall"
)

func sameOwner(a, b fs.FileInfo) bool {
	first, second := a.Sys().(*syscall.Stat_t), b.Sys().(*syscall.Stat_t)
	return first.Uid == second.Uid && first.Gid == second.Gid
}

func stageOwnedByAnotherEditor(root *os.Root, stage string) bool {
	info, err := root.Lstat(stage)
	return err == nil && info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid())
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
	err = file.Chown(int(owner.Uid), int(owner.Gid))
	if !errors.Is(err, fs.ErrPermission) || owner.Uid == staged.Sys().(*syscall.Stat_t).Uid || original.Mode()&0o020 == 0 {
		return err
	}
	// A shared editor can keep the manifest group and permissions even when
	// the system forbids transferring the staged file to the previous owner.
	group := int(owner.Gid)
	if group != os.Getegid() {
		groups, groupErr := os.Getgroups()
		if groupErr != nil || !slices.Contains(groups, group) {
			return err
		}
	}
	return file.Chown(-1, group)
}
