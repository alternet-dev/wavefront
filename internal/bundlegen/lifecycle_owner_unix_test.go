//go:build darwin || linux

package bundlegen

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
	root, pending := stageRemovalForRecovery(t)
	stage := pending.Stage
	if err := root.Chmod(stage, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Chmod(stage, 0o755) })
	if err := recoverRemoval(root, pending, nil, func(*os.Root, string) bool { return true }); err != nil {
		t.Fatalf("recover from another editor's read-only stage: %v", err)
	}
	remaining, abandoned, err := bundle.DirectoryRemovalRecovery(root)
	if err != nil || remaining != nil || len(abandoned) != 0 {
		t.Fatalf("recovery left an active removal record: %v, %v, %v", remaining, abandoned, err)
	}
	if err := recoverInterruptedEdits(root); err != nil {
		t.Fatalf("the published removal blocked later edits: %v", err)
	}
	got, err := root.ReadFile(resolutionName)
	if err != nil || string(got) != string(pending.Resolution) {
		t.Fatalf("read published manifest: %v", err)
	}
}

func TestLifecycleRecoveryIsolatesPublishedResolution(t *testing.T) {
	root, pending := stageRemovalForRecovery(t)
	staged, err := root.OpenFile(filepath.Join(pending.Stage, resolutionName), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	if err := Remove(root.Name(), pending.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := staged.WriteAt([]byte("version: 2\n"), 0); err != nil {
		t.Fatal(err)
	}
	got, err := root.ReadFile(resolutionName)
	if err != nil || string(got) != string(pending.Resolution) {
		t.Errorf("write through the old stage changed the live manifest: %q, %v", got, err)
	}
}

func TestLifecycleRejectsSaveBeforeRemovalPublication(t *testing.T) {
	root, pending := stageRemovalForRecovery(t)
	saved := []byte("# operator save during removal\n" + string(pending.Resolution))
	if err := root.WriteFile(resolutionName, saved, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func() error{
		"load":    func() error { _, err := bundle.Load(root.Name()); return err },
		"pack":    func() error { return Pack(root.Name(), filepath.Join(t.TempDir(), "bundle.tar.gz")) },
		"recover": func() error { return Remove(root.Name(), pending.Version) },
	} {
		if err := read(); err == nil || !strings.Contains(err.Error(), "resolution.yaml changed") {
			t.Errorf("%s with a conflicting manifest: %v", name, err)
		}
	}
	if _, err := root.Stat(filepath.Join(pending.Stage, "layer")); err != nil {
		t.Errorf("the layer backup should remain available: %v", err)
	}
	if got, err := root.ReadFile(resolutionName); err != nil || string(got) != string(saved) {
		t.Errorf("recovery replaced the saved manifest: %q, %v", got, err)
	}
}

func TestLifecycleAcceptsSaveAfterRecoveryPublishedFreshManifest(t *testing.T) {
	root, pending := stageRemovalForRecovery(t)
	// Publish the recovery and leave the original stage and record in place.
	if err := publishRecoveredRemoval(root, pending.Stage, pending); err != nil {
		t.Fatal(err)
	}
	saved := "# later operator save\n" + string(pending.Resolution)
	savePath := bundle.TemporaryEntryPrefix + "operator-save"
	if err := root.WriteFile(savePath, []byte(saved), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := root.Rename(savePath, resolutionName); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Load(root.Name()); err != nil {
		t.Errorf("Load after a valid save: %v", err)
	}
	if err := Pack(root.Name(), filepath.Join(t.TempDir(), "bundle.tar.gz")); err != nil {
		t.Errorf("Pack after a valid save: %v", err)
	}
	if err := recoverInterruptedEdits(root); err != nil {
		t.Errorf("Recover after a valid save: %v", err)
	}
	if got, err := root.ReadFile(resolutionName); err != nil || string(got) != saved {
		t.Errorf("recovery replaced the later save: %q, %v", got, err)
	}
}

func stageRemovalForRecovery(t *testing.T) (*os.Root, *bundle.PendingRemoval) {
	t.Helper()
	dir, stagePath := heldBundle(t)
	root := openLifecycleTestRoot(t, dir)
	if err := root.RemoveAll(bundle.TemporaryEntryPrefix + "edit-lock"); err != nil {
		t.Fatal(err)
	}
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
	staged := filepath.Join(stage, resolutionName)
	if err := root.WriteFile(staged, revised, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := root.Stat(resolutionName)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Chmod(staged, info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := bundle.StageRemoval(root, stage, old, []byte(heldResolution), revised); err != nil {
		t.Fatal(err)
	}
	if err := root.Rename(old, backup); err != nil {
		t.Fatal(err)
	}
	pending, _, err := bundle.DirectoryRemovalRecovery(root)
	if err != nil || pending == nil {
		t.Fatalf("read interrupted removal: %v", err)
	}
	return root, pending
}
