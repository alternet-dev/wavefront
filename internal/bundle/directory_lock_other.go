//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package bundle

import "os"

func lockDirectory(dir string, edit bool) (func(), error) {
	return lockDirectoryWithMkdir(dir, edit)
}

func lockDirectoryForRead(*os.Root) (func(), error) {
	return func() {}, nil
}
