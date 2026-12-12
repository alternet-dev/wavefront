package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/alternet-dev/wavefront/internal/bundletest"
)

func TestDirectorySnapshotRejectsVanishedLiveManifestWithPendingRemoval(t *testing.T) {
	dir := bundletest.Dir(t, "")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const old = "2024-10"
	const original = `version: 1
overrides:
  - contract_version: 2024-10
    route: {target: old}
  - contract_version: 2024-11
    route: {target: current}
`
	revised, err := ResolutionWithoutVersion([]byte(original), old)
	if err != nil {
		t.Fatal(err)
	}
	const stage = StagingDirectoryPrefix + "removal"
	if err := root.MkdirAll(filepath.Join(stage, "layer"), 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, dir, original)
	bundletest.WriteResolution(t, filepath.Join(dir, stage), string(revised))
	if err := StageRemoval(root, stage, old, []byte(original), revised); err != nil {
		t.Fatal(err)
	}
	view, err := readDirectoryEdit(directorySource{FS: snapshotSource{root: root}}, true)
	if err != nil || view.resolution == nil {
		t.Fatalf("select staged manifest: %v", err)
	}
	if err := root.Remove(fileResolution); err != nil {
		t.Fatal(err)
	}
	snapshot := DirectorySnapshot{view: view, files: make(map[string]snapshotEntry)}
	if _, err := load(&snapshot, dir); !errors.Is(err, ErrDirectoryChanged) {
		t.Errorf("validate snapshot after the live manifest vanished: %v, want a retry", err)
	}
}

func TestDirectorySnapshotRejectsMissingListedManifest(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, fileResolution)
	if err := os.WriteFile(manifest, []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	file, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	names, err := file.Readdirnames(-1)
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(manifest, filepath.Join(dir, TemporaryEntryPrefix+"save")); err != nil {
		t.Fatal(err)
	}
	source := snapshotSource{root: root}
	if entries, err := source.readDirEntries(".", names); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("metadata lookup for a moved manifest returned %v, %v, want a missing file error", entries, err)
	}
}
