package bundle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

// LockDirectoryForEdit serializes bundle mutations before they read live state.
func LockDirectoryForEdit(root *os.Root) (func(), error) {
	unlock, err := lockDirectoryForWrite(root)
	if err != nil {
		return nil, fmt.Errorf("lock bundle directory for edit: %w", err)
	}
	return unlock, nil
}

// ReadDirectory runs read under a shared lock and checks for overlapping
// writers when advisory locking is unavailable.
func ReadDirectory(dir string, read func() error) error {
	return readLockedDirectory(dir, func(fs.FS) error { return read() })
}

func readLockedDirectory(dir string, read func(fs.FS) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return &ReadError{File: dir, Err: err}
	}
	defer root.Close()
	source := root.FS()
	return readDirectory(dir, source, func() (func(), error) {
		return lockDirectoryForRead(root)
	}, func() error { return read(source) })
}

// ReadDirectorySnapshot validates the logical bundle at root and calls read
// with the view used to validate it. A shared read lock protects the
// callback where available. With the portable lock, an overlapping edit can
// invalidate the snapshot after read returns. Publish results only after
// ReadDirectorySnapshot succeeds.
func ReadDirectorySnapshot(root *os.Root, read func(DirectorySnapshot) error) error {
	source := directorySource{FS: snapshotSource{root: root}}
	return readDirectory(root.Name(), root.FS(), func() (func(), error) {
		return lockDirectoryForRead(root)
	}, func() error {
		view, err := readDirectoryEdit(source, true)
		if err != nil {
			return &ReadError{File: root.Name(), Err: err}
		}
		snapshot := DirectorySnapshot{view: view, files: make(map[string]snapshotEntry)}
		if _, err := snapshot.readFile(fileResolution); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return &ReadError{File: fileResolution, Err: err}
		}
		if _, err := load(&snapshot, root.Name()); err != nil {
			return fmt.Errorf("verify source bundle: %w", err)
		}
		return read(snapshot)
	})
}

func readDirectory(dir string, source fs.FS, lock func() (func(), error), read func() error) error {
	before, held, err := portableReadGeneration(source)
	// The hold may belong to an editor that died, so read past it and accept
	// the result only if the bundle root did not change. Read the generation
	// first and check it last, because it changes before a layer is restored.
	var entries []fs.FileInfo
	if err == nil && held {
		entries, err = rootEntries(source)
	}
	if err != nil {
		return &ReadError{File: dir, Err: err}
	}
	unlock, err := lock()
	if err != nil {
		return &ReadError{File: dir, Err: err}
	}
	defer unlock()
	readErr := read()
	if held {
		err = checkRootEntries(source, entries)
	}
	if err == nil {
		err = checkReadGeneration(source, before)
	}
	// An overlapping edit can also move files that the read needs.
	if readErr != nil && !errors.Is(err, ErrDirectoryChanged) {
		return readErr
	}
	if err != nil {
		return &ReadError{File: dir, Err: err}
	}
	return nil
}

// ValidateDirectoryEdit checks the effect of replacing resolution.yaml and
// omitting a layer before those changes are published. A nil resolution or
// empty layer name leaves that part of the directory view unchanged.
func ValidateDirectoryEdit(root *os.Root, resolution []byte, omitLayer string) error {
	source, err := readDirectoryEdit(directorySource{FS: root.FS()}, true)
	if err != nil {
		return err
	}
	if resolution != nil {
		source.resolution = resolution
	}
	if omitLayer != "" {
		source.omitLayer = omitLayer
	}
	_, err = load(source, root.Name())
	return err
}

func readDirectoryEdit(source directorySource, readResolution bool) (directoryEdit, error) {
	view := directoryEdit{directorySource: source}
	if readResolution {
		pending, err := pendingDirectoryRemoval(source)
		if err != nil {
			return view, err
		}
		if pending != nil && !pending.Published {
			view.resolution = pending.Resolution
			view.omitLayer = pending.Version
		}
	}
	replacement, err := pendingDirectoryReplacement(source)
	if err == nil && replacement != nil && !replacement.Published {
		view.replacement = replacement
	}
	return view, err
}

type directoryEdit struct {
	directorySource
	resolution  []byte
	omitLayer   string
	replacement *PendingReplacement
}

func (s directoryEdit) readFile(name string) ([]byte, error) {
	if name == fileResolution && s.resolution != nil {
		return s.resolution, nil
	}
	return s.directorySource.readFile(s.physicalPath(name))
}

func (s directoryEdit) physicalPath(name string) string {
	if s.replacement != nil {
		version, rest, _ := strings.Cut(name, "/")
		if version == s.replacement.Version {
			return path.Join(s.replacement.Backup, rest)
		}
	}
	return name
}

func (s directoryEdit) readDir(name string) ([]fs.DirEntry, error) {
	entries, err := s.directorySource.readDir(s.physicalPath(name))
	if err != nil || name != "." {
		return entries, err
	}
	if s.replacement != nil {
		info, err := fs.Lstat(s.FS, s.physicalPath(s.replacement.Version))
		if err != nil {
			return nil, err
		}
		entries = append(entries, layerBackupEntry{DirEntry: fs.FileInfoToDirEntry(info), version: s.replacement.Version})
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	}
	if s.omitLayer != "" {
		entries = slices.DeleteFunc(entries, func(entry fs.DirEntry) bool {
			return entry.Name() == s.omitLayer
		})
	}
	return entries, nil
}

type layerBackupEntry struct {
	fs.DirEntry
	version string
}

func (e layerBackupEntry) Name() string { return e.version }
