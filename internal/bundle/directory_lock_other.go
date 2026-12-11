//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package bundle

import "os"

func lockDirectoryForWrite(root *os.Root) (func(), error) {
	return lockDirectoryWithMkdir(root)
}

func lockDirectoryForRead(*os.Root) (func(), error) {
	return func() {}, nil
}
