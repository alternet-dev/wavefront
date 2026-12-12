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

	"github.com/alternet-dev/wavefront/internal/bundletest"
	"golang.org/x/sys/unix"
)

func TestDirectoryLockFallsBackWithoutFlock(t *testing.T) {
	dir := t.TempDir()
	root := openLockTestRoot(t, dir)
	flock := func(int, int) error { return unix.EOPNOTSUPP }
	unlockRead, err := lockUnixDirectory(root, false, flock)
	if err != nil {
		t.Fatalf("read lock on a filesystem without flock: %v", err)
	}
	unlockRead()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("reader modified the bundle: %v, %v", entries, err)
	}
	unlockEdit, err := lockUnixDirectory(root, true, flock)
	if err != nil {
		t.Fatalf("write lock on a filesystem without flock: %v", err)
	}
	if unlock, err := lockUnixDirectory(root, true, flock); !errors.Is(err, os.ErrExist) {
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
	root := openLockTestRoot(t, dir)
	unlock, err := lockUnixDirectory(root, false, func(int, int) error { return unix.ENOLCK })
	if unlock != nil {
		unlock()
	}
	if !errors.Is(err, unix.ENOLCK) {
		t.Fatalf("read lock error = %v, want ENOLCK", err)
	}
}

func TestDirectoryReadAllowsPrivateUninitializedHold(t *testing.T) {
	dir := t.TempDir()
	root := openLockTestRoot(t, dir)
	unlock, err := lockDirectoryWithMkdir(root)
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
	root := openLockTestRoot(t, dir)
	for _, flockErr := range []error{unix.EBADF, unix.EOPNOTSUPP} {
		t.Run(flockErr.Error(), func(t *testing.T) {
			unlock, err := lockUnixDirectory(root, true, func(int, int) error { return flockErr })
			if err != nil {
				t.Fatalf("fallback edit lock: %v", err)
			}
			defer unlock()
			if again, err := lockUnixDirectory(root, true, func(int, int) error { return flockErr }); !errors.Is(err, os.ErrExist) {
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
	root := openLockTestRoot(t, dir)
	for _, release := range []bool{true, false} {
		var unlock func()
		err := ReadDirectory(dir, func() error {
			var err error
			unlock, err = lockDirectoryWithMkdir(root)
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

func TestDirectoryReadUsesLockedBundleAfterPathSwap(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "bundle")
	other := filepath.Join(parent, "other")
	for path, revision := range map[string]string{dir: "original", other: "replacement"} {
		if err := os.MkdirAll(filepath.Join(path, directoryEditLock), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{fileResolution, filepath.Join(directoryEditLock, "generation")} {
			if err := os.WriteFile(filepath.Join(path, name), []byte(revision), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := readSource(dir, func(source bundleSource) error {
		if _, err := source.readDir("."); err != nil {
			return err
		}
		if err := os.Rename(dir, filepath.Join(parent, "old")); err != nil {
			return err
		}
		if err := os.Rename(other, dir); err != nil {
			return err
		}
		manifest, err := source.readFile(fileResolution)
		if err == nil && string(manifest) != "original" {
			t.Errorf("manifest came from %q, want the locked directory", manifest)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDirectoryReadRelativeToWorkingDirectory(t *testing.T) {
	parent := t.TempDir()
	release := filepath.Join(parent, "release")
	next := filepath.Join(parent, "next")
	for dir, contents := range map[string]string{release: "original", next: "next"} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fileResolution), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(parent, "current")
	if err := os.Symlink(release, alias); err != nil {
		t.Fatal(err)
	}
	t.Chdir(alias)
	switchRelease := func(dir string, read func(fs.FS) error) error {
		if err := os.Rename(release, filepath.Join(parent, "previous")); err != nil {
			return err
		}
		if err := os.Rename(next, release); err != nil {
			return err
		}
		return readLockedDirectory(dir, read)
	}
	err := readDirectorySource(".", switchRelease, func(s bundleSource) error {
		got, err := s.readFile(fileResolution)
		if err == nil && string(got) != "original" {
			t.Errorf("manifest = %q, want original working directory", got)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDirectoryLoadFollowsAbsoluteManifestLinkWithinBundle(t *testing.T) {
	dir := bundletest.Dir(t, "")
	bundletest.WriteResolution(t, dir, "version: 1\noverrides:\n  - contract_version: 2024-11\n    route: {target: linked}\n")
	manifest := filepath.Join(dir, fileResolution)
	target := filepath.Join(dir, TemporaryEntryPrefix+"manifest")
	if err := os.Rename(manifest, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, manifest); err != nil {
		t.Fatal(err)
	}
	b, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if contract, ok := b.Lookup("/v3/echo", "POST", "2024-11"); !ok || contract.Target() != "linked" {
		t.Error("the linked manifest did not supply its routing override")
	}
}

func TestDirectoryLoadFollowsAbsoluteManifestLinkThroughBundleAlias(t *testing.T) {
	dir := bundletest.Dir(t, "")
	bundletest.WriteResolution(t, dir, "version: 1\noverrides:\n  - contract_version: 2024-11\n    route: {target: linked}\n")
	alias := filepath.Join(t.TempDir(), "deployed")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, fileResolution)
	const target = TemporaryEntryPrefix + "manifest"
	if err := os.Rename(manifest, filepath.Join(dir, target)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(alias, target), manifest); err != nil {
		t.Fatal(err)
	}
	b, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if contract, ok := b.Lookup("/v3/echo", "POST", "2024-11"); !ok || contract.Target() != "linked" {
		t.Error("the linked manifest did not supply its routing override")
	}
}

func TestDirectoryReadMissingAbsoluteLinkWithinBundle(t *testing.T) {
	dir := t.TempDir()
	for _, target := range []string{"missing.yaml", "missing/routes.yaml"} {
		t.Run(target, func(t *testing.T) {
			const name = "routes.yaml"
			link := filepath.Join(dir, name)
			if err := os.Symlink(filepath.Join(dir, target), link); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(link)
			if _, err := ReadFile(dir, name); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("ReadFile with a missing target = %v, want fs.ErrNotExist", err)
			}
		})
	}
}

func TestDirectoryReadAbsoluteLinkAfterBundleAliasChanges(t *testing.T) {
	dir := t.TempDir()
	const name = "routes.yaml"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, name), filepath.Join(dir, fileResolution)); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), alias+".next"); err != nil {
		t.Fatal(err)
	}
	if err := readSource(alias, func(source bundleSource) error {
		if err := os.Rename(alias+".next", alias); err != nil {
			return err
		}
		data, err := source.readFile(fileResolution)
		if err == nil && string(data) != "original" {
			t.Errorf("read manifest after bundle switch: got %q", data)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDirectoryReadRejectsDifferentMountView(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	const name = "routes.yaml"
	for path, contents := range map[string]string{dir: "opened view", other: "other view"} {
		if err := os.WriteFile(filepath.Join(path, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(other, name), filepath.Join(dir, fileResolution)); err != nil {
		t.Fatal(err)
	}
	// Bind mounts can have the same root file identity and different children.
	// Model that identity without requiring privileged mounts in the test.
	alias, err := os.Stat(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := readSource(dir, func(src bundleSource) error {
		s := src.(directorySource)
		s.FS = mountViewFS{s.FS.(fs.ReadLinkFS), alias}
		if data, err := s.readFile(fileResolution); err == nil {
			t.Errorf("read a manifest from a different mount view: %q", data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type mountViewFS struct {
	fs.ReadLinkFS
	alias fs.FileInfo
}

func (s mountViewFS) Stat(name string) (fs.FileInfo, error) {
	if name == "." {
		return s.alias, nil
	}
	return fs.Stat(s.ReadLinkFS, name)
}

func TestDirectoryLoadChecksAbsoluteManifestLinkAgainstOpenedBundle(t *testing.T) {
	parent := t.TempDir()
	deploy := filepath.Join(parent, "deploy")
	release := filepath.Join(parent, "release")
	for _, dir := range []string{filepath.Join(deploy, "bundle"), filepath.Join(release, "subdir")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	actual := filepath.Join(release, "bundle")
	if err := os.Rename(bundletest.Dir(t, ""), actual); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(release, "subdir"), filepath.Join(deploy, "current")); err != nil {
		t.Fatal(err)
	}
	const target = TemporaryEntryPrefix + "manifest"
	outside := filepath.Join(deploy, "bundle", target)
	inside := filepath.Join(actual, target)
	for _, name := range []string{outside, inside} {
		if err := os.WriteFile(name, []byte("version: 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	manifest := filepath.Join(actual, fileResolution)
	// A parent step after a symlink is resolved by the filesystem.
	configured := deploy + "/current/../bundle"
	if err := os.Symlink(outside, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(configured); err == nil {
		t.Error("Load substituted a similarly named file from the opened bundle")
	}
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inside, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(configured); err != nil {
		t.Errorf("Load with a link inside the opened bundle: %v", err)
	}
}

func TestDirectoryPortableLockPreservesGroupWrite(t *testing.T) {
	dir := t.TempDir()
	root := openLockTestRoot(t, dir)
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
	rootInfo, err := root.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockDirectoryWithMkdir(root)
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
	if got, want := info.Sys().(*syscall.Stat_t).Gid, rootInfo.Sys().(*syscall.Stat_t).Gid; got != want {
		t.Errorf("lock directory group = %d, want bundle group %d", got, want)
	}
}

func TestDirectoryPortableLockLetsItsCreatorWrite(t *testing.T) {
	// A group member can create the lock in a bundle its owner cannot write to,
	// and then owns the lock directory.
	if got := lockStateMode(0o570); got != 0o770 {
		t.Errorf("lock directory mode = %o, want 770", got)
	}
}

func TestDirectoryReadAllowsUninitializedPortableHold(t *testing.T) {
	dir := t.TempDir()
	root := openLockTestRoot(t, dir)
	unlock, err := lockDirectoryWithMkdir(root)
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

func openLockTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}
