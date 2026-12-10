//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package bundlegen

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	cryptorand "crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alternet-dev/wavefront/internal/bundle"
)

// Pack writes a deterministic archive. Source entries are opened through
// openat relative to a pinned bundle directory file descriptor so the walk
// cannot be redirected by a concurrent rename, and the archive is installed
// through a destination parent descriptor it has already checked is outside
// the bundle.
func Pack(bundleDir, output string) error {
	root, err := openDir(bundleDir)
	if err != nil {
		return fmt.Errorf("open bundle directory: %w", err)
	}
	defer unix.Close(root)
	if err := outputOutsideBundle(bundleDir, output); err != nil {
		return err
	}
	if err := Verify(bundleDir); err != nil {
		return fmt.Errorf("verify source bundle: %w", err)
	}
	tmp, err := os.CreateTemp("", ".wavefront-bundle-*.tar.gz")
	if err != nil {
		return fmt.Errorf("create archive: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := readPackView(bundleDir, func(view packView) error {
		return writePackedBundle(tmp, root, view)
	}); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync archive: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close archive: %w", err)
	}
	if err := Verify(tmp.Name()); err != nil {
		return fmt.Errorf("verify packed archive: %w", err)
	}
	return installArchive(root, tmp.Name(), output)
}

func openDir(name string) (int, error) {
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return -1, err
	}
	return unix.Open(resolved, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
}

func outputOutsideBundle(bundleDir, output string) error {
	bundle, err := filepath.EvalSymlinks(bundleDir)
	if err != nil {
		return fmt.Errorf("resolve bundle directory: %w", err)
	}
	bi, err := os.Stat(bundle)
	if err != nil {
		return fmt.Errorf("stat bundle directory: %w", err)
	}
	p, err := filepath.Abs(filepath.Dir(output))
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}
	for {
		if i, e := os.Stat(p); e == nil && os.SameFile(bi, i) {
			return fmt.Errorf("archive output must be outside the canonical bundle directory")
		}
		n := filepath.Dir(p)
		if n == p {
			break
		}
		p = n
	}
	return nil
}

func writePackedBundle(dst *os.File, root int, view packView) error {
	gz, err := gzip.NewWriterLevel(dst, gzip.BestCompression)
	if err != nil {
		return err
	}
	gz.ModTime, gz.OS = time.Time{}, 255
	tw := tar.NewWriter(gz)
	var state packState
	if err := writeDir(tw, root, "", &state, view); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("finish tar archive: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("finish gzip archive: %w", err)
	}
	return nil
}

func writeDir(tw *tar.Writer, dir int, prefix string, state *packState, view packView) error {
	copyFD, err := unix.Dup(dir)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(copyFD), "bundle directory")
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return fmt.Errorf("read bundle directory: %w", err)
	}
	byName := make(map[string]os.DirEntry, len(entries))
	names := make([]string, 0, len(entries)+1)
	for _, entry := range entries {
		byName[entry.Name()] = entry
		names = append(names, entry.Name())
	}
	if view.replacement != nil && byName[view.replacement.Version] == nil {
		names = append(names, view.replacement.Version)
	}
	sort.Strings(names)
	for _, base := range names {
		if view.replacement != nil && base == view.replacement.Version {
			if err := writePreviousLayer(tw, dir, state, view.replacement); err != nil {
				return err
			}
			continue
		}
		if prefix == "" {
			temporary, err := bundle.IsTemporaryEntry(byName[base], func(name string) error {
				var info unix.Stat_t
				return unix.Fstatat(dir, name, &info, unix.AT_SYMLINK_NOFOLLOW)
			})
			if err != nil {
				return fmt.Errorf("check bundle entry %s: %w", base, err)
			}
			if temporary {
				continue
			}
		}
		// O_NONBLOCK prevents blocking when the entry is a FIFO that has no
		// writer; fstat below then rejects it as a non-regular file.
		fd, err := unix.Openat(dir, base, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return fmt.Errorf("open bundle entry %s: %w", base, err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			unix.Close(fd)
			return err
		}
		name := prefix + base
		if len(name) > maxPackPathBytes {
			unix.Close(fd)
			return fmt.Errorf("bundle entry path %s exceeds %d bytes", name, maxPackPathBytes)
		}
		state.entries++
		if state.entries > maxPackEntries {
			unix.Close(fd)
			return fmt.Errorf("bundle has more than %d entries", maxPackEntries)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			err = writeDir(tw, fd, name+"/", state, packView{})
			unix.Close(fd)
			if err != nil {
				return err
			}
			continue
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			unix.Close(fd)
			return fmt.Errorf("bundle entry %s is not a regular file", name)
		}
		size := st.Size
		if view.resolution != nil && name == resolutionName {
			size = int64(len(view.resolution))
		}
		if size < 0 || size > maxPackBytes || state.totalBytes > maxPackBytes-size {
			unix.Close(fd)
			return fmt.Errorf("bundle exceeds %d bytes", maxPackBytes)
		}
		src := os.NewFile(uintptr(fd), name)
		h := &tar.Header{Name: name, Mode: int64(st.Mode & 0o777), Size: size, ModTime: time.Time{}, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tw.WriteHeader(h); err != nil {
			src.Close()
			return err
		}
		var input io.Reader = src
		if view.resolution != nil && name == resolutionName {
			input = bytes.NewReader(view.resolution)
		}
		_, copyErr := io.Copy(tw, input)
		closeErr := src.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		state.totalBytes += size
	}
	return nil
}

func writePreviousLayer(tw *tar.Writer, root int, state *packState, replacement *bundle.PendingReplacement) error {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	stage, err := unix.Openat(root, replacement.Stage, flags, 0)
	if err != nil {
		return fmt.Errorf("open replacement stage: %w", err)
	}
	defer unix.Close(stage)
	backup, err := unix.Openat(stage, bundle.PreviousLayerDirectory, flags, 0)
	if err != nil {
		return fmt.Errorf("open previous layer: %w", err)
	}
	defer unix.Close(backup)
	state.entries++
	if state.entries > maxPackEntries {
		return fmt.Errorf("bundle has more than %d entries", maxPackEntries)
	}
	return writeDir(tw, backup, replacement.Version+"/", state, packView{})
}

func installArchive(root int, source, output string) error {
	abs, err := filepath.Abs(output)
	if err != nil {
		return err
	}
	parentPath, base := filepath.Dir(abs), filepath.Base(abs)
	if err := os.MkdirAll(parentPath, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	parent, err := openDir(parentPath)
	if err != nil {
		return fmt.Errorf("open output directory: %w", err)
	}
	defer unix.Close(parent)
	inside, err := withinDir(parent, root)
	if err != nil {
		return fmt.Errorf("check archive output containment: %w", err)
	}
	if inside {
		return fmt.Errorf("archive output must be outside the canonical bundle directory")
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	var id [12]byte
	if _, err := cryptorand.Read(id[:]); err != nil {
		return err
	}
	name := fmt.Sprintf(".wavefront-bundle-%x.tar.gz", id)
	fd, err := unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return err
	}
	tmp := os.NewFile(uintptr(fd), name)
	_, copyErr := io.Copy(tmp, input)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = unix.Unlinkat(parent, name, 0)
		if copyErr != nil {
			return copyErr
		}
		if syncErr != nil {
			return syncErr
		}
		return closeErr
	}
	if err := unix.Renameat(parent, name, parent, base); err != nil {
		_ = unix.Unlinkat(parent, name, 0)
		return fmt.Errorf("install archive: %w", err)
	}
	return nil
}

func withinDir(dir, ancestor int) (bool, error) {
	var ancestorStat unix.Stat_t
	if err := unix.Fstat(ancestor, &ancestorStat); err != nil {
		return false, err
	}
	c, err := unix.Dup(dir)
	if err != nil {
		return false, err
	}
	defer unix.Close(c)
	for {
		var currentStat unix.Stat_t
		if err := unix.Fstat(c, &currentStat); err != nil {
			return false, err
		}
		if sameDirectory(currentStat, ancestorStat) {
			return true, nil
		}
		p, err := unix.Openat(c, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return false, err
		}
		var parentStat unix.Stat_t
		if err := unix.Fstat(p, &parentStat); err != nil {
			unix.Close(p)
			return false, err
		}
		if sameDirectory(parentStat, currentStat) {
			unix.Close(p)
			return false, nil
		}
		unix.Close(c)
		c = p
	}
}

func sameDirectory(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino
}
