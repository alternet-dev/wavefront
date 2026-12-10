package bundle

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

// DirectorySnapshot presents the logical paths and contents of a validated
// bundle, including any changes readers see during recovery.
type DirectorySnapshot struct {
	view     directoryEdit
	manifest fs.FileInfo
}

func (s *DirectorySnapshot) captureManifest() error {
	s.view.resolutionPinned = true
	file, err := s.view.Open(fileResolution)
	if errors.Is(err, fs.ErrNotExist) && s.view.resolution == nil {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	s.manifest, err = file.Stat()
	if err != nil {
		return err
	}
	if !s.manifest.Mode().IsRegular() {
		return fmt.Errorf("bundle entry %s is not a regular file", fileResolution)
	}
	if s.view.resolution == nil {
		s.view.resolution, err = io.ReadAll(file)
	}
	return err
}

func (s DirectorySnapshot) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := s.checkPath(name); err != nil {
		return nil, err
	}
	entries, err := s.view.readDir(name)
	if err == nil && name == "." {
		hasManifest := slices.ContainsFunc(entries, func(entry fs.DirEntry) bool {
			return entry.Name() == fileResolution
		})
		if hasManifest != (s.manifest != nil) {
			return nil, errDirectoryChanged
		}
		entries = slices.DeleteFunc(entries, func(entry fs.DirEntry) bool {
			return IsTemporaryEntry(entry.Name())
		})
	}
	return entries, err
}

// OpenFile opens a listed file only if it still matches the directory entry.
func (s DirectorySnapshot) OpenFile(name string, entry fs.DirEntry) (fs.File, error) {
	if err := s.checkPath(name); err != nil {
		return nil, err
	}
	expected, err := entry.Info()
	if err != nil {
		return nil, err
	}
	file, err := s.view.Open(s.view.physicalPath(name))
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("bundle entry %s is not a regular file", name)
	}
	if !os.SameFile(expected, info) {
		file.Close()
		return nil, fmt.Errorf("bundle entry %s changed while packing", name)
	}
	if name == fileResolution {
		if s.manifest == nil || !os.SameFile(s.manifest, info) {
			file.Close()
			return nil, fmt.Errorf("bundle entry %s changed while packing", name)
		}
		return snapshotManifest{
			File: file,
			data: bytes.NewReader(s.view.resolution),
			info: snapshotManifestInfo{FileInfo: s.manifest, size: int64(len(s.view.resolution))},
		}, nil
	}
	return file, nil
}

func (s DirectorySnapshot) checkPath(name string) error {
	if !fs.ValidPath(name) {
		return &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	base, _, _ := strings.Cut(name, "/")
	if IsTemporaryEntry(base) || base == s.view.omitLayer {
		return &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return nil
}

type snapshotManifest struct {
	fs.File
	data *bytes.Reader
	info snapshotManifestInfo
}

func (m snapshotManifest) Read(p []byte) (int, error) { return m.data.Read(p) }
func (m snapshotManifest) Stat() (fs.FileInfo, error) { return m.info, nil }

type snapshotManifestInfo struct {
	fs.FileInfo
	size int64
}

func (m snapshotManifestInfo) Size() int64 { return m.size }

type snapshotSource struct{ root *os.Root }

func (s snapshotSource) Open(name string) (fs.File, error) {
	file, err := openSnapshotEntry(s.root, name)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.IsDir() && !info.Mode().IsRegular() {
		err = fmt.Errorf("bundle entry %s is not a regular file or directory", name)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (s snapshotSource) ReadDir(name string) ([]fs.DirEntry, error) {
	file, err := openSnapshotEntry(s.root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	names, err := file.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	return s.readDirEntries(name, names)
}

func (s snapshotSource) readDirEntries(name string, names []string) ([]fs.DirEntry, error) {
	slices.Sort(names)
	entries := make([]fs.DirEntry, 0, len(names))
	for _, base := range names {
		// Go 1.25 resolves Readdir's metadata using the file's original
		// path. Resolve it through the pinned root instead.
		info, err := s.Lstat(path.Join(name, base))
		if name == "." && IsTemporaryEntry(base) && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, fs.FileInfoToDirEntry(info))
	}
	return entries, nil
}

func (s snapshotSource) ReadLink(name string) (string, error) {
	return fs.ReadLink(s.root.FS(), name)
}

func (s snapshotSource) Lstat(name string) (fs.FileInfo, error) {
	return fs.Lstat(s.root.FS(), name)
}
