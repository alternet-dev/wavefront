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
	view        directoryEdit
	files       map[string]snapshotEntry
	bytes       int64
	rootEntries []fs.DirEntry
}

type snapshotEntry struct {
	info fs.FileInfo
	data []byte
}

func (s *DirectorySnapshot) readFile(name string) ([]byte, error) {
	if entry, ok := s.files[name]; ok {
		if entry.info == nil {
			return nil, fs.ErrNotExist
		}
		return entry.data, nil
	}
	file, err := s.view.Open(s.view.physicalPath(name))
	if errors.Is(err, fs.ErrNotExist) {
		if name == fileResolution && s.view.resolution != nil {
			return nil, ErrDirectoryChanged
		}
		s.files[name] = snapshotEntry{}
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("bundle entry %s is not a regular file", name)
	}
	limit := maxArchiveBytes - s.bytes
	var data []byte
	if name == fileResolution && s.view.resolution != nil {
		data = s.view.resolution
		if int64(len(data)) > limit {
			return nil, snapshotSizeError()
		}
	} else {
		data, err = readSnapshotFile(file, info.Size(), limit)
		if err != nil {
			return nil, err
		}
	}
	s.files[name] = snapshotEntry{info: info, data: data}
	s.bytes += int64(len(data))
	return data, nil
}

func (s *DirectorySnapshot) readDir(name string) ([]fs.DirEntry, error) {
	entries, err := s.listDir(name)
	if err == nil && name == "." {
		s.rootEntries = entries
	}
	return entries, err
}

func (s DirectorySnapshot) ReadDir(name string) ([]fs.DirEntry, error) {
	if err := s.checkPath(name); err != nil {
		return nil, err
	}
	entries, err := s.listDir(name)
	if err == nil && name == "." {
		hasManifest := slices.ContainsFunc(entries, func(entry fs.DirEntry) bool {
			return entry.Name() == fileResolution
		})
		if hasManifest != (s.files[fileResolution].info != nil) ||
			!slices.EqualFunc(s.rootEntries, entries, func(a, b fs.DirEntry) bool {
				return a.Name() == b.Name() && a.Type() == b.Type()
			}) {
			return nil, ErrDirectoryChanged
		}
	}
	return entries, err
}

func (s DirectorySnapshot) listDir(name string) ([]fs.DirEntry, error) {
	entries, err := s.view.readDir(name)
	if err == nil && name == "." {
		entries = slices.DeleteFunc(entries, func(entry fs.DirEntry) bool {
			return IsTemporaryEntry(entry.Name())
		})
	}
	return entries, err
}

// OpenFile opens a file from the logical bundle.
func (s DirectorySnapshot) OpenFile(name string) (fs.File, error) {
	return s.openFile(name, nil)
}

// OpenListedFile opens a file only if it still matches the directory listing.
func (s DirectorySnapshot) OpenListedFile(name string, entry fs.DirEntry) (fs.File, error) {
	expected, err := entry.Info()
	if err != nil {
		return nil, err
	}
	return s.openFile(name, expected)
}

func (s DirectorySnapshot) openFile(name string, expected fs.FileInfo) (fs.File, error) {
	if err := s.checkPath(name); err != nil {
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
	if expected != nil && !os.SameFile(expected, info) {
		file.Close()
		return nil, fmt.Errorf("bundle entry %s changed while packing", name)
	}
	if validated, ok := s.files[name]; ok {
		if validated.info == nil || !os.SameFile(validated.info, info) {
			file.Close()
			return nil, fmt.Errorf("bundle entry %s changed while packing", name)
		}
		return snapshotFile{
			File: file,
			data: bytes.NewReader(validated.data),
			info: snapshotFileInfo{FileInfo: validated.info, size: int64(len(validated.data))},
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

type snapshotFile struct {
	fs.File
	data *bytes.Reader
	info snapshotFileInfo
}

func (m snapshotFile) Read(p []byte) (int, error) { return m.data.Read(p) }
func (m snapshotFile) Stat() (fs.FileInfo, error) { return m.info, nil }

type snapshotFileInfo struct {
	fs.FileInfo
	size int64
}

func (m snapshotFileInfo) Size() int64 { return m.size }

type snapshotSource struct{ root *os.Root }

// Recovery can read both the live and staged manifests before validation starts.
func (s snapshotSource) ReadFile(name string) ([]byte, error) {
	file, err := s.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return readSnapshotFile(file, info.Size(), maxArchiveBytes)
}

func readSnapshotFile(file io.Reader, size, limit int64) ([]byte, error) {
	if size < 0 || size > limit {
		return nil, snapshotSizeError()
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, snapshotSizeError()
	}
	return data, err
}

func snapshotSizeError() error { return fmt.Errorf("bundle exceeds %d bytes", maxArchiveBytes) }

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
