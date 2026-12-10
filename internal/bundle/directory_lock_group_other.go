//go:build !(aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos)

package bundle

import "io/fs"

func matchLockGroup(_ string, _ fs.FileInfo) error { return nil }
