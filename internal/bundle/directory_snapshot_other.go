//go:build !(aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos)

package bundle

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

func openSnapshotEntry(root *os.Root, name string) (*os.File, error) {
	expected, err := fs.Lstat(root.FS(), name)
	if err != nil {
		return nil, err
	}
	if !expected.IsDir() && !expected.Mode().IsRegular() {
		return nil, fmt.Errorf("bundle entry %s is not a regular file or directory", name)
	}
	file, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !os.SameFile(expected, info) {
		file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("bundle entry %s changed while packing", name)
	}
	return file, nil
}
