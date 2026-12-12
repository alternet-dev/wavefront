//go:build darwin || linux

package bundlegen

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

func TestPackViewHoldsReadLockThroughArchiveWalk(t *testing.T) {
	dir := bundletest.Dir(t, "")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	writer, err := openDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(writer)
	if err := unix.Flock(writer, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		switch {
		case errors.Is(err, unix.EBADF), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EOPNOTSUPP),
			errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EINVAL):
			t.Skipf("filesystem does not support exclusive flock on the directory: %v", err)
		default:
			t.Fatal(err)
		}
	}
	if err := unix.Flock(writer, unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, filepath.Join(t.TempDir(), "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bundletest.Dir(t, ""), dir); err != nil {
		t.Fatal(err)
	}
	if err := bundle.ReadDirectorySnapshot(root, func(bundle.DirectorySnapshot) error {
		err := unix.Flock(writer, unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) {
			t.Errorf("writer lock during archive walk = %v, want contention", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(writer, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Errorf("writer lock after archive walk: %v", err)
	}
}

func TestPackViewUsesPinnedDirectory(t *testing.T) {
	const original = `version: 1
overrides:
  - contract_version: 2024-10
    route: {target: legacy}
  - contract_version: 2024-11
    route: {target: original}
`
	const revised = `version: 1
overrides:
  - contract_version: 2024-11
    route: {target: original}
`
	dir := bundletest.Dir(t, "")
	bundletest.WriteResolution(t, dir, original)
	stage := filepath.Join(dir, bundle.StagingDirectoryPrefix+"removal")
	if err := os.MkdirAll(filepath.Join(stage, "layer"), 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, stage, revised)
	if err := bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), "2024-10", []byte(original), []byte(revised)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Rename(dir, filepath.Join(t.TempDir(), "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bundletest.Dir(t, ""), dir); err != nil {
		t.Fatal(err)
	}
	if err := bundle.ReadDirectorySnapshot(root, func(view bundle.DirectorySnapshot) error {
		entries, err := view.ReadDir(".")
		if err != nil {
			return err
		}
		const manifest = "resolution.yaml"
		index := slices.IndexFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == manifest })
		if index < 0 {
			t.Fatal("manifest is missing from the snapshot listing")
		}
		file, err := view.OpenListedFile(manifest, entries[index])
		if err != nil {
			return err
		}
		defer file.Close()
		raw, err := io.ReadAll(file)
		if err != nil {
			return err
		}
		if string(raw) != revised {
			t.Errorf("staged manifest = %q, want the manifest from the pinned directory", raw)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
