//go:build !(aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos)

package bundle

import (
	"io/fs"
	"os"
)

func matchLockGroup(_ *os.Root, _ string, _ fs.FileInfo) error { return nil }
