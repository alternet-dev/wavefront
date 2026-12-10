//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package bundle

import (
	"errors"
	"os"
	"path/filepath"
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
	if _, err := os.Stat(filepath.Join(dir, TemporaryEntryPrefix+"edit-lock")); !os.IsNotExist(err) {
		t.Errorf("release left the portable lock directory: %v", err)
	}
}
