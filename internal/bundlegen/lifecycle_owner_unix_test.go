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
