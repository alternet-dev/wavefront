//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package bundle

func lockDirectory(dir string, edit bool) (func(), error) {
	return lockDirectoryWithMkdir(dir, edit)
}
