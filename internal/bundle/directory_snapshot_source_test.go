package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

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
