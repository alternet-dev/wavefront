package bundlegen

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

func TestLifecycleRemovalUsesLockedDirectory(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires a filesystem that supports moving an open directory")
	}
	descriptors := bundletest.FDSBytes(t)
	oldLayer := bundletest.Layer{Name: "2024-10", Descriptors: descriptors, OpenAPI: bundletest.ValidOpenAPI,
		Versions: strings.ReplaceAll(bundletest.ValidVersions, "2024-11", "2024-10")}
	dir := bundletest.MultiDir(t, oldLayer,
		bundletest.Layer{Name: "2024-11", Descriptors: descriptors, OpenAPI: bundletest.ValidOpenAPI,
			Versions: bundletest.ValidVersions},
	)
	root := openLifecycleTestRoot(t, dir)
	moved := filepath.Join(t.TempDir(), "bundle")
	func() {
		unlock, err := bundle.LockDirectoryForEdit(root)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if err := os.Rename(dir, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(bundletest.MultiDir(t, oldLayer), dir); err != nil {
			t.Fatal(err)
		}
		if err := removeFromDirectory(root, oldLayer.Name); err != nil {
			t.Fatal(err)
		}
	}()
	if _, err := bundle.Load(dir); err != nil {
		t.Errorf("replacement bundle changed: %v", err)
	}
	if _, err := bundle.Load(moved); err != nil {
		t.Errorf("edited bundle is invalid: %v", err)
	}
	if _, err := os.Stat(filepath.Join(moved, "2024-10")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old layer in the locked directory: %v", err)
	}
}

func TestLifecycleNewResolutionKeepsConcurrentManifest(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const staged = "staged.yaml"
	if err := root.WriteFile(staged, []byte("version: 1 # staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const concurrent = "version: 1 # concurrent\n"
	if err := root.WriteFile(resolutionName, []byte(concurrent), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := (resolutionFile{}).publish(root, staged); !errors.Is(err, errResolutionChanged) {
		t.Fatalf("publish over a concurrent manifest: %v", err)
	}
	got, err := root.ReadFile(resolutionName)
	if err != nil || string(got) != concurrent {
		t.Fatalf("concurrent manifest changed: %v", err)
	}
}

func TestLifecycleReplaceLayerWithOrdinaryRenames(t *testing.T) {
	for _, tc := range []struct {
		name   string
		staged bool
		want   string
	}{
		{"install", true, "new"},
		{"restore", false, "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root := openLifecycleTestRoot(t, dir)
			stage, err := makeStagingDirectory(root, ".")
			if err != nil {
				t.Fatal(err)
			}
			live, staged := "live", filepath.Join(stage, "layer")
			writeLayer := func(path, contents string) {
				t.Helper()
				if err := root.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := root.WriteFile(filepath.Join(path, "versions.yaml"), []byte(contents), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			writeLayer(live, "old")
			if tc.staged {
				writeLayer(staged, "new")
			}
			keep, err := replaceLayer(root, staged, live, func(*os.Root, string, string) error {
				return errors.New("directory exchange unavailable")
			})
			if keep || (tc.staged && err != nil) || (!tc.staged && !errors.Is(err, os.ErrNotExist)) {
				t.Errorf("replaceLayer: keep = %t, error = %v", keep, err)
			}
			got, err := root.ReadFile(filepath.Join(live, "versions.yaml"))
			if err != nil || string(got) != tc.want {
				t.Errorf("live layer = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestLifecycleRemovalKeepsResolutionWhenLayerMoveFails(t *testing.T) {
	dir := t.TempDir()
	root := openLifecycleTestRoot(t, dir)
	path := resolutionName
	const previous = "version: 1 # original\n"
	if err := root.WriteFile(path, []byte(previous), 0o640); err != nil {
		t.Fatal(err)
	}
	original, err := snapshotResolution(root, path)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := makeStagingDirectory(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stage, resolutionName)
	replacement, err := original.stage(root, staged, []byte("version: 1 # replacement\n"))
	if err != nil {
		t.Fatal(err)
	}

	// A failed layer rename must leave the live manifest untouched.
	keep, err := publishDirectoryEdit(root, stage, "missing-layer", original, replacement)
	if keep || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("publishDirectoryEdit: keep stage = %t, error = %v", keep, err)
	}
	if err := replacement.checkCurrent(root, staged); err != nil {
		t.Fatalf("staged manifest should still be in staging: %v", err)
	}
	if err := original.checkCurrent(root, path); err != nil {
		t.Fatalf("original resolution was not restored: %v", err)
	}
}

func TestLifecycleRemovalRestoresLayerWhenManifestRenameFails(t *testing.T) {
	dir := t.TempDir()
	root := openLifecycleTestRoot(t, dir)
	path := resolutionName
	const previous = "version: 1 # original\n"
	if err := root.WriteFile(path, []byte(previous), 0o640); err != nil {
		t.Fatal(err)
	}
	original, err := snapshotResolution(root, path)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := makeStagingDirectory(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stage, resolutionName)
	replacement, err := original.stage(root, staged, []byte("version: 1 # replacement\n"))
	if err != nil {
		t.Fatal(err)
	}
	live := "old"
	if err := root.Mkdir(live, 0o755); err != nil {
		t.Fatal(err)
	}
	layer, err := root.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Remove(staged); err != nil {
		t.Fatal(err)
	}
	keep, err := publishDirectoryEdit(root, stage, "old", original, replacement)
	if keep || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "publish resolution.yaml") {
		t.Fatalf("publishDirectoryEdit: keep stage = %t, error = %v", keep, err)
	}
	got, err := root.Stat(live)
	if err != nil || !os.SameFile(layer, got) {
		t.Errorf("original layer was not restored: %v", err)
	}
	if err := original.checkCurrent(root, path); err != nil {
		t.Errorf("live resolution changed: %v", err)
	}
}

func openLifecycleTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}
