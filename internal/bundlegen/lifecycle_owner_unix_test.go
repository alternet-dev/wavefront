//go:build darwin || linux

package bundlegen

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type manifestOwner struct {
	fs.FileInfo
	stat syscall.Stat_t
}

func (o manifestOwner) Sys() any { return &o.stat }

func TestLifecyclePreservesSharedResolutionEditing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged editor")
	}
	for _, mode := range []fs.FileMode{0o660, 0o640} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, resolutionName)
			if err := os.WriteFile(path, []byte("version: 1\n"), mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			original, err := snapshotResolution(path)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate the manifest of a different owner in the editor's group.
			// The staged file still exercises the real ownership syscalls.
			owner := manifestOwner{original.info, *original.info.Sys().(*syscall.Stat_t)}
			owner.stat.Uid = 0
			owner.stat.Gid = uint32(os.Getegid())
			original.info = owner
			staged, err := original.stage(filepath.Join(dir, "staged.yaml"), original.data)
			if mode == 0o640 {
				if !errors.Is(err, fs.ErrPermission) {
					t.Fatalf("stage error = %v, want permission error for a group read-only manifest", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			stat := staged.info.Sys().(*syscall.Stat_t)
			if stat.Uid != uint32(os.Geteuid()) || stat.Gid != owner.stat.Gid || staged.info.Mode().Perm() != mode {
				t.Errorf("staged manifest has %d:%d %o, want editor UID, shared group and %o", stat.Uid, stat.Gid, staged.info.Mode().Perm(), mode)
			}
		})
	}
}

func TestLifecycleRecoversReplacementFromReadOnlyStage(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged editor")
	}
	dir := t.TempDir()
	const version = "1.0.0"
	live := filepath.Join(dir, version)
	stage, err := makeStagingDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(stage, 0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
	})
	staged := filepath.Join(stage, "layer")
	for _, layer := range []string{live, staged} {
		if err := os.Mkdir(layer, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	previous, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	exchange := func(string, string) error { return errors.New("directory exchange unavailable") }
	if _, err := replaceLayer(staged, live, exchange); err != nil {
		t.Fatal(err)
	}
	// Recreate the interrupted state before the staged layer was installed.
	if err := os.Rename(live, staged); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stage, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := recoverReplacement(dir); err != nil {
		t.Fatalf("recover replacement with bundle-root write access: %v", err)
	}
	restored, err := os.Stat(live)
	if err != nil || !os.SameFile(previous, restored) {
		t.Fatalf("previous layer was not restored: %v", err)
	}
	if err := recoverReplacement(dir); err != nil {
		t.Errorf("staging cleanup still blocks later edits: %v", err)
	}
}
