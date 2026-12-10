package bundlegen

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
			stage, err := makeStagingDirectory(dir)
			if err != nil {
				t.Fatal(err)
			}
			live, staged := filepath.Join(dir, "live"), filepath.Join(stage, "layer")
			writeLayer := func(path, contents string) {
				t.Helper()
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "versions.yaml"), []byte(contents), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			writeLayer(live, "old")
			if tc.staged {
				writeLayer(staged, "new")
			}
			keep, err := replaceLayer(staged, live, func(string, string) error {
				return errors.New("directory exchange unavailable")
			})
			if keep || (tc.staged && err != nil) || (!tc.staged && !errors.Is(err, os.ErrNotExist)) {
				t.Errorf("replaceLayer: keep = %t, error = %v", keep, err)
			}
			got, err := os.ReadFile(filepath.Join(live, "versions.yaml"))
			if err != nil || string(got) != tc.want {
				t.Errorf("live layer = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestLifecycleRemovalKeepsResolutionWhenLayerMoveFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, resolutionName)
	const previous = "version: 1 # original\n"
	if err := os.WriteFile(path, []byte(previous), 0o640); err != nil {
		t.Fatal(err)
	}
	original, err := snapshotResolution(path)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := makeStagingDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stage, resolutionName)
	replacement, err := original.stage(staged, []byte("version: 1 # replacement\n"))
	if err != nil {
		t.Fatal(err)
	}

	// A failed layer rename must leave the live manifest untouched.
	keep, err := publishDirectoryEdit(dir, stage, "missing-layer", original, replacement)
	if keep || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("publishDirectoryEdit: keep stage = %t, error = %v", keep, err)
	}
	if err := replacement.checkCurrent(staged); err != nil {
		t.Fatalf("staged manifest should still be in staging: %v", err)
	}
	if err := original.checkCurrent(path); err != nil {
		t.Fatalf("original resolution was not restored: %v", err)
	}
}

func TestLifecycleRemovalRestoresLayerWhenManifestRenameFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, resolutionName)
	const previous = "version: 1 # original\n"
	if err := os.WriteFile(path, []byte(previous), 0o640); err != nil {
		t.Fatal(err)
	}
	original, err := snapshotResolution(path)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := makeStagingDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stage, resolutionName)
	replacement, err := original.stage(staged, []byte("version: 1 # replacement\n"))
	if err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "old")
	if err := os.Mkdir(live, 0o755); err != nil {
		t.Fatal(err)
	}
	layer, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	keep, err := publishDirectoryEdit(dir, stage, "old", original, replacement)
	if keep || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "publish resolution.yaml") {
		t.Fatalf("publishDirectoryEdit: keep stage = %t, error = %v", keep, err)
	}
	got, err := os.Stat(live)
	if err != nil || !os.SameFile(layer, got) {
		t.Errorf("original layer was not restored: %v", err)
	}
	if err := original.checkCurrent(path); err != nil {
		t.Errorf("live resolution changed: %v", err)
	}
}
