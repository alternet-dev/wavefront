//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package bundle

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDirectoryLockFallsBackWithoutFlock(t *testing.T) {
	dir := t.TempDir()
	flock := func(int, int) error { return unix.EOPNOTSUPP }
	unlockRead, err := lockUnixDirectory(dir, false, flock)
	if err != nil {
		t.Fatalf("read lock on a filesystem without flock: %v", err)
	}
	unlockRead()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("reader modified the bundle: %v, %v", entries, err)
	}
	unlockEdit, err := lockUnixDirectory(dir, true, flock)
	if err != nil {
		t.Fatalf("write lock on a filesystem without flock: %v", err)
	}
	if unlock, err := lockUnixDirectory(dir, true, flock); !errors.Is(err, os.ErrExist) {
		t.Errorf("second write lock error = %v, want existing lock", err)
		if err == nil {
			unlock()
		}
	}
	unlockEdit()
	if _, err := os.Stat(filepath.Join(dir, TemporaryEntryPrefix+"edit-lock", "held")); !os.IsNotExist(err) {
		t.Errorf("release left the portable lock directory: %v", err)
	}
}

func TestDirectoryEditLockHandlesReadOnlyFlockAndLegacyNames(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{TemporaryEntryPrefix + "edit-lock", TemporaryEntryPrefix + "lock"} {
		layer := filepath.Join(dir, name)
		if err := os.Mkdir(layer, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(layer, fileVersions), []byte("legacy"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, flockErr := range []error{unix.EBADF, unix.EOPNOTSUPP} {
		t.Run(flockErr.Error(), func(t *testing.T) {
			unlock, err := lockUnixDirectory(dir, true, func(int, int) error { return flockErr })
			if err != nil {
				t.Fatalf("fallback edit lock: %v", err)
			}
			defer unlock()
			if again, err := lockUnixDirectory(dir, true, func(int, int) error { return flockErr }); !errors.Is(err, os.ErrExist) {
				if err == nil {
					again()
				}
				t.Errorf("second fallback edit lock error = %v, want existing lock", err)
			}
		})
	}
}

func TestDirectoryReadRejectsOverlappingPortableEdit(t *testing.T) {
	dir := t.TempDir()
	for _, release := range []bool{true, false} {
		var unlock func()
		err := ReadDirectory(dir, func() error {
			var err error
			unlock, err = lockDirectoryWithMkdir(dir, true)
			if err == nil && release {
				unlock()
				unlock = nil
			}
			return err
		})
		if unlock != nil {
			unlock()
		}
		if err == nil || !strings.Contains(err.Error(), "retry") {
			t.Errorf("read overlapping portable edit (released = %t): %v", release, err)
		}
	}
}
