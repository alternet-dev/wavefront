//go:build darwin || linux

package bundlegen

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/alternet-dev/wavefront/internal/bundle"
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
			root := openLifecycleTestRoot(t, dir)
			path := resolutionName
			if err := root.WriteFile(path, []byte("version: 1\n"), mode); err != nil {
				t.Fatal(err)
			}
			if err := root.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			original, err := snapshotResolution(root, path)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate the manifest of a different owner in the editor's group.
			// The staged file still exercises the real ownership syscalls.
			owner := manifestOwner{original.info, *original.info.Sys().(*syscall.Stat_t)}
			owner.stat.Uid = 0
			owner.stat.Gid = uint32(os.Getegid())
			original.info = owner
			staged, err := original.stage(root, "staged.yaml", original.data)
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
	root := openLifecycleTestRoot(t, dir)
	const version = "1.0.0"
	live := version
	stage, err := makeStagingDirectory(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Chmod(stage, 0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
	})
	staged := filepath.Join(stage, "layer")
	for _, layer := range []string{live, staged} {
		if err := root.Mkdir(layer, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	previous, err := root.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	exchange := func(*os.Root, string, string) error { return errors.New("directory exchange unavailable") }
	if _, err := replaceLayer(root, staged, live, exchange); err != nil {
		t.Fatal(err)
	}
	// Recreate the interrupted state before the staged layer was installed.
	if err := root.Rename(live, staged); err != nil {
		t.Fatal(err)
	}
	if err := root.Chmod(stage, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := recoverReplacement(root); err != nil {
		t.Fatalf("recover replacement with bundle-root write access: %v", err)
	}
	restored, err := root.Stat(live)
	if err != nil || !os.SameFile(previous, restored) {
		t.Fatalf("previous layer was not restored: %v", err)
	}
	if err := recoverReplacement(root); err != nil {
		t.Errorf("staging cleanup still blocks later edits: %v", err)
	}
}

func TestLifecycleRecoversRemovalFromReadOnlyStage(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged editor")
	}
	dir, stagePath := heldBundle(t)
	root := openLifecycleTestRoot(t, dir)
	stage := filepath.Base(stagePath)
	const old = "1.0.0"
	revised, err := bundle.ResolutionWithoutVersion([]byte(heldResolution), old)
	if err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(stage, "layer")
	if err := root.RemoveAll(backup); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(filepath.Join(stage, resolutionName), revised, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := bundle.StageRemoval(root, stage, old, []byte(heldResolution), revised); err != nil {
		t.Fatal(err)
	}
	if err := root.Rename(old, backup); err != nil {
		t.Fatal(err)
	}
	if err := root.Chmod(stage, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Chmod(stage, 0o755) })
	pending, _, err := bundle.DirectoryRemovalRecovery(root)
	if err != nil || pending == nil {
		t.Fatalf("read interrupted removal: %v", err)
	}
	if err := publishRecoveredRemoval(root, stage, pending); err != nil {
		t.Fatalf("publish from a read-only stage: %v", err)
	}
	pending, _, err = bundle.DirectoryRemovalRecovery(root)
	if err != nil || pending == nil || !pending.Published {
		t.Fatalf("recovery did not recognize the published manifest: %v, %v", pending, err)
	}
	got, err := root.ReadFile(resolutionName)
	if err != nil || string(got) != string(revised) {
		t.Fatalf("read published manifest: %v", err)
	}
}
