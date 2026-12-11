//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

func TestDirectoryReadRejectsFlockFailure(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockUnixDirectory(dir, false, func(int, int) error { return unix.ENOLCK })
	if unlock != nil {
		unlock()
	}
	if !errors.Is(err, unix.ENOLCK) {
		t.Fatalf("read lock error = %v, want ENOLCK", err)
	}
}

func TestDirectoryReadAllowsPrivateUninitializedHold(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockDirectoryWithMkdir(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	state := filepath.Join(dir, directoryEditLock)
	if err := os.Mkdir(filepath.Join(state, "held"), 0o700); err != nil {
		t.Fatal(err)
	}
	source := privateHoldFS{os.DirFS(dir)}
	if err := readDirectory(dir, source, func() (func(), error) {
		return func() {}, nil
	}, func() error { return nil }); err != nil {
		t.Fatalf("read with a private abandoned hold: %v", err)
	}
}

type privateHoldFS struct{ fs.FS }

func (s privateHoldFS) ReadLink(name string) (string, error) { return fs.ReadLink(s.FS, name) }

func (s privateHoldFS) Lstat(name string) (fs.FileInfo, error) {
	if name == directoryEditLock+"/held/generation" {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: fs.ErrPermission}
	}
	return fs.Lstat(s.FS, name)
}

func TestDirectoryEditLockHandlesReadOnlyFlock(t *testing.T) {
	dir := t.TempDir()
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

func TestDirectoryPortableLockPreservesGroupWrite(t *testing.T) {
	dir := t.TempDir()
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range groups {
		if group != os.Getegid() && os.Chown(dir, -1, group) == nil {
			break
		}
	}
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	root, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockDirectoryWithMkdir(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	info, err := os.Stat(filepath.Join(dir, directoryEditLock))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o770 {
		t.Errorf("lock directory mode = %o, want 770", got)
	}
	if got, want := info.Sys().(*syscall.Stat_t).Gid, root.Sys().(*syscall.Stat_t).Gid; got != want {
		t.Errorf("lock directory group = %d, want bundle group %d", got, want)
	}
}

func TestDirectoryPortableLockLetsItsCreatorWrite(t *testing.T) {
	dir := t.TempDir()
	// A group member can create the lock in a bundle its owner cannot write to,
	// and then owns the lock directory.
	if err := os.Chmod(dir, 0o570); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(t.TempDir(), "edit-lock")
	if err := createLockState(dir, lock); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(lock)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o770 {
		t.Errorf("lock directory mode = %o, want 770", got)
	}
}

func TestDirectoryReadAllowsUninitializedPortableHold(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockDirectoryWithMkdir(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := os.Mkdir(filepath.Join(dir, directoryEditLock, "held"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ReadDirectory(dir, func() error { return nil }); err != nil {
		t.Errorf("read with a hold that never began editing: %v", err)
	}
}

func TestDirectoryReadRejectsOversizedGeneration(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, directoryEditLock)
	if err := os.Mkdir(state, 0o755); err != nil {
		t.Fatal(err)
	}
	generation := filepath.Join(state, "generation")
	if err := os.WriteFile(generation, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	err := ReadDirectory(dir, func() error {
		t.Error("started a read with an invalid generation")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "generation") {
		t.Errorf("oversized generation: %v", err)
	}
}
