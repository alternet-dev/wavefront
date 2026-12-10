//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package bundlegen

import (
	"compress/gzip"
	cryptorand "crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/alternet-dev/wavefront/internal/bundle"
)

// Pack writes a deterministic archive. Source entries are opened through
// openat relative to a pinned bundle directory file descriptor so the walk
// cannot be redirected by a concurrent rename, and the archive is installed
// through a destination parent descriptor it has already checked is outside
// the bundle.
func Pack(bundleDir, output string) error {
	directory, err := os.OpenRoot(bundleDir)
	if err != nil {
		return fmt.Errorf("open bundle directory: %w", err)
	}
	defer directory.Close()
	file, err := directory.Open(".")
	if err != nil {
		return fmt.Errorf("open bundle directory: %w", err)
	}
	defer file.Close()
	root := int(file.Fd())
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat bundle directory: %w", err)
	}
	if err := outputOutsideBundle(info, output); err != nil {
		return err
	}
	tmp, err := os.CreateTemp("", ".wavefront-bundle-*.tar.gz")
	if err != nil {
		return fmt.Errorf("create archive: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := bundle.ReadDirectorySnapshot(directory, func(view bundle.DirectorySnapshot) error {
		return writePackedBundle(tmp, view, gzip.BestCompression, "")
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

func outputOutsideBundle(bundleInfo os.FileInfo, output string) error {
	p, err := filepath.Abs(filepath.Dir(output))
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}
	for {
		if i, e := os.Stat(p); e == nil && os.SameFile(bundleInfo, i) {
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
