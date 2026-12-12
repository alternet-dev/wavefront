//go:build !(aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos)

package bundlegen

import (
	"io/fs"
	"os"
)

func sameOwner(_, _ fs.FileInfo) bool { return true }

func preserveOwner(_ *os.File, _ fs.FileInfo) error { return nil }

func stageOwnedByAnotherEditor(_ *os.Root, _ string) bool { return false }
