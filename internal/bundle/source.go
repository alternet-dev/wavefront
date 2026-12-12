package bundle

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// maxArchiveBytes bounds the memory committed before a packed bundle has
// passed schema validation. Bundle archives are operator-owned input, but a
// corrupt gzip size or tar header must still fail rather than exhaust the
// process. A canonical bundle above this size can still be loaded as a
// directory.
const (
	maxArchiveBytes     int64 = 1 << 30
	maxArchiveEntries         = 100_000
	maxArchivePathBytes       = 4 << 10
)

// ArchiveError reports a packed bundle that cannot be decompressed or whose
// tar shape is unsafe or unsupported.
type ArchiveError struct {
	File string
	Err  error
}

func (e *ArchiveError) Error() string {
	return fmt.Sprintf("read bundle archive %s: %v", e.File, e.Err)
}
func (e *ArchiveError) Unwrap() error { return e.Err }

// bundleSource is the read interface over a bundle, whether it lives in a
// directory or was expanded from a packed archive.
type bundleSource interface {
	readFile(name string) ([]byte, error)
	readDir(name string) ([]fs.DirEntry, error)
}

type directorySource struct {
	fs.FS
	links manifestLinkRoot
}

func (s directorySource) readFile(name string) ([]byte, error) {
	data, err := fs.ReadFile(s.FS, name)
	if err == nil || s.links.dir == "" {
		return data, err
	}
	target, linkErr := fs.ReadLink(s.FS, name)
	if linkErr != nil || !filepath.IsAbs(target) {
		return nil, err
	}
	// Translate the link into the same mount view as the locked root. Two
	// bind mounts can share a directory inode but expose different children.
	pinned, statErr := fs.Stat(s.FS, ".")
	if statErr != nil {
		return nil, err
	}
	relative, linkErr := s.links.relativeManifestLink(pinned, target)
	if relative == "" {
		return nil, err
	}
	if linkErr != nil {
		return nil, linkErr
	}
	return fs.ReadFile(s.FS, filepath.ToSlash(relative))
}

func (s directorySource) readDir(name string) ([]fs.DirEntry, error) {
	return fs.ReadDir(s.FS, name)
}

type memorySource struct {
	files map[string][]byte
	dirs  map[string]struct{}
}

func (s *memorySource) readFile(name string) ([]byte, error) {
	data, ok := s.files[name]
	if !ok {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	return data, nil
}

func (s *memorySource) readDir(name string) ([]fs.DirEntry, error) {
	if name != "." {
		if _, ok := s.dirs[name]; !ok {
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
		}
	}
	var entries []fs.DirEntry
	for dirname := range s.dirs {
		if path.Dir(dirname) == name {
			entries = append(entries, memoryDirEntry{name: path.Base(dirname), dir: true})
		}
	}
	for filename, data := range s.files {
		if path.Dir(filename) == name {
			entries = append(entries, memoryDirEntry{name: path.Base(filename), size: int64(len(data))})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

type memoryDirEntry struct {
	name string
	dir  bool
	size int64
}

var errArchiveExpanded = errors.New("archive expands beyond configured limit")

// archiveLimitReader applies the expansion limit to every byte emitted by the
// gzip stream, including tar metadata and bytes after tar's end markers.
// Reading one byte beyond the limit distinguishes a stream exactly at the
// limit from one that continues past it.
type archiveLimitReader struct {
	r         io.Reader
	remaining int64
}

func (r *archiveLimitReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		var one [1]byte
		n, err := r.r.Read(one[:])
		if n > 0 {
			return 0, errArchiveExpanded
		}
		return 0, err
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.r.Read(p)
	r.remaining -= int64(n)
	return n, err
}

func (e memoryDirEntry) Name() string      { return e.name }
func (e memoryDirEntry) IsDir() bool       { return e.dir }
func (e memoryDirEntry) Type() fs.FileMode { return e.Mode().Type() }
func (e memoryDirEntry) Info() (fs.FileInfo, error) {
	return e, nil
}
func (e memoryDirEntry) Size() int64        { return e.size }
func (e memoryDirEntry) ModTime() time.Time { return time.Time{} }
func (e memoryDirEntry) Sys() any           { return nil }
func (e memoryDirEntry) Mode() fs.FileMode {
	if e.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}

// readSource reads a locked directory or an archive expanded into memory.
func readSource(bundlePath string, read func(bundleSource) error) error {
	f, err := openBundleFile(bundlePath)
	if err != nil {
		return &ReadError{File: bundlePath, Err: err}
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return &ReadError{File: bundlePath, Err: err}
	}
	if info.IsDir() {
		f.Close()
		return readDirectorySource(bundlePath, readLockedDirectory, read)
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return &ReadError{File: bundlePath, Err: errors.New("bundle path is neither a directory nor a regular archive file")}
	}
	source, err := readArchive(f, bundlePath)
	if err != nil {
		return err
	}
	return read(source)
}

func readDirectorySource(dir string, withLock func(string, func(fs.FS) error) error, read func(bundleSource) error) error {
	// Open the same path we use to interpret absolute links. The deployment
	// alias can change while we wait for the directory's read lock.
	links := manifestRootFor(dir)
	if links.dir != "" {
		dir = links.dir
	}
	return withLock(dir, func(source fs.FS) error {
		return read(directorySource{FS: source, links: links})
	})
}

func readArchive(f *os.File, filename string) (bundleSource, error) {
	defer f.Close()

	// Limit raw bytes before gzip.NewReader so the gzip header (including FNAME
	// and FCOMMENT fields) counts against the budget, not just the decompressed
	// content.
	limitedFile := &archiveLimitReader{r: f, remaining: maxArchiveBytes}
	gz, err := gzip.NewReader(limitedFile)
	if err != nil {
		return nil, &ArchiveError{File: filename, Err: fmt.Errorf("gzip header: %w", err)}
	}

	source := &memorySource{files: map[string][]byte{}, dirs: map[string]struct{}{}}
	seen := map[string]struct{}{}
	limited := &archiveLimitReader{r: gz, remaining: maxArchiveBytes}
	tr := tar.NewReader(limited)
	var total int64
	entryCount := 0
	implicitDirCount := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, &ArchiveError{File: filename, Err: fmt.Errorf("tar stream: %w", err)}
		}
		entryCount++
		if entryCount > maxArchiveEntries {
			return nil, &ArchiveError{File: filename, Err: fmt.Errorf("archive contains more than %d entries", maxArchiveEntries)}
		}

		name, err := archivePath(hdr.Name, hdr.Typeflag == tar.TypeDir)
		if err != nil {
			return nil, &ArchiveError{File: filename, Err: err}
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, &ArchiveError{File: filename, Err: fmt.Errorf("duplicate archive entry %q", hdr.Name)}
		}
		seen[name] = struct{}{}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if _, exists := source.files[name]; exists {
				return nil, &ArchiveError{File: filename, Err: fmt.Errorf("archive entry %q conflicts with a file", hdr.Name)}
			}
			source.dirs[name] = struct{}{}
		case tar.TypeReg, 0: // NUL is the legacy tar type for a regular file.
			if _, exists := source.dirs[name]; exists {
				return nil, &ArchiveError{File: filename, Err: fmt.Errorf("archive entry %q conflicts with a directory", hdr.Name)}
			}
			if hdr.Size < 0 || hdr.Size > maxArchiveBytes-total {
				return nil, &ArchiveError{File: filename, Err: fmt.Errorf("archive expands beyond %d bytes", maxArchiveBytes)}
			}
			data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
			if err != nil {
				return nil, &ArchiveError{File: filename, Err: fmt.Errorf("read %q: %w", hdr.Name, err)}
			}
			if int64(len(data)) != hdr.Size {
				return nil, &ArchiveError{File: filename, Err: fmt.Errorf("entry %q declared %d bytes but contained %d", hdr.Name, hdr.Size, len(data))}
			}
			total += hdr.Size
			source.files[name] = data
		default:
			return nil, &ArchiveError{File: filename, Err: fmt.Errorf("archive entry %q has unsupported type %d", hdr.Name, hdr.Typeflag)}
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if _, exists := source.files[parent]; exists {
				return nil, &ArchiveError{File: filename, Err: fmt.Errorf("archive entry %q has file parent %q", hdr.Name, parent)}
			}
			if _, exists := source.dirs[parent]; !exists {
				implicitDirCount++
				if entryCount+implicitDirCount > maxArchiveEntries {
					return nil, &ArchiveError{File: filename, Err: fmt.Errorf("archive contains more than %d entries", maxArchiveEntries)}
				}
				source.dirs[parent] = struct{}{}
			}
		}
	}
	// tar.Reader stops at the archive's end markers. Drain the gzip member so
	// its checksum and trailer are validated before the source is accepted.
	// gzip's default multistream behavior also rejects a malformed following
	// member or trailing bytes rather than silently ignoring them.
	if _, err := io.Copy(io.Discard, limited); err != nil {
		if errors.Is(err, errArchiveExpanded) {
			return nil, &ArchiveError{File: filename, Err: fmt.Errorf("archive expands beyond %d bytes", maxArchiveBytes)}
		}
		return nil, &ArchiveError{File: filename, Err: fmt.Errorf("gzip trailer: %w", err)}
	}
	if err := gz.Close(); err != nil {
		return nil, &ArchiveError{File: filename, Err: fmt.Errorf("gzip trailer: %w", err)}
	}
	return source, nil
}

// archivePath accepts only canonical, relative slash-separated paths. This
// rejects traversal, absolute paths, platform-specific separators, and two
// spellings that could otherwise address the same in-memory file.
func archivePath(name string, isDir bool) (string, error) {
	if len(name) > maxArchivePathBytes {
		return "", fmt.Errorf("archive entry path exceeds %d bytes", maxArchivePathBytes)
	}
	if strings.HasSuffix(name, "/") && !isDir {
		return "", fmt.Errorf("archive entry has invalid path %q", name)
	}
	trimmed := name
	if isDir {
		trimmed = strings.TrimSuffix(name, "/")
	}
	if trimmed == "" || strings.Contains(trimmed, "\\") || path.IsAbs(trimmed) {
		return "", fmt.Errorf("archive entry has invalid path %q", name)
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != trimmed {
		return "", fmt.Errorf("archive entry has invalid path %q", name)
	}
	return clean, nil
}

// ReadFile reads a file relative to a canonical bundle directory or packed
// archive. It is used by bundle tooling that needs source documents without
// duplicating the archive reader.
func ReadFile(bundlePath, name string) ([]byte, error) {
	files, err := ReadFiles(bundlePath, name)
	if err != nil {
		return nil, err
	}
	return files[0], nil
}

// ReadFiles reads files from one canonical bundle directory or packed archive
// snapshot. It is used when related source documents must not be mixed across
// separate archive opens.
func ReadFiles(bundlePath string, names ...string) ([][]byte, error) {
	files := make([][]byte, len(names))
	err := readSource(bundlePath, func(source bundleSource) error {
		if directory, ok := source.(directorySource); ok {
			view, err := readDirectoryEdit(directory, slices.Contains(names, fileResolution))
			if err != nil {
				return &ReadError{File: bundlePath, Err: err}
			}
			source = view
		}
		for i, name := range names {
			data, err := source.readFile(name)
			if err != nil {
				return &ReadError{File: name, Err: err}
			}
			files[i] = data
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}
