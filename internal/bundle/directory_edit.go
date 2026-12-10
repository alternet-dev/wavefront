package bundle

import (
	"fmt"
	"io/fs"
	"os"
	"slices"
)

// LockDirectoryForEdit serializes bundle mutations before they read live state.
func LockDirectoryForEdit(dir string) (func(), error) {
	unlock, err := lockDirectory(dir, true)
	if err != nil {
		return nil, fmt.Errorf("lock bundle directory for edit: %w", err)
	}
	return unlock, nil
}

// ValidateDirectoryEdit checks the effect of replacing resolution.yaml and
// omitting a layer before those changes are published. A nil resolution or
// empty layer name leaves that part of the directory view unchanged.
func ValidateDirectoryEdit(dir string, resolution []byte, omitLayer string) error {
	source := directoryEdit{directorySource{os.DirFS(dir)}, resolution, omitLayer}
	_, err := load(source, dir)
	return err
}

type directoryEdit struct {
	directorySource
	resolution []byte
	omitLayer  string
}

func (s directoryEdit) readFile(name string) ([]byte, error) {
	if name == fileResolution && s.resolution != nil {
		return s.resolution, nil
	}
	return s.directorySource.readFile(name)
}

func (s directoryEdit) readDir(name string) ([]fs.DirEntry, error) {
	entries, err := s.directorySource.readDir(name)
	if err != nil || name != "." || s.omitLayer == "" {
		return entries, err
	}
	return slices.DeleteFunc(entries, func(entry fs.DirEntry) bool {
		return entry.Name() == s.omitLayer
	}), nil
}
