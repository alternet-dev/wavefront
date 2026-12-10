package bundlegen

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLifecycleRemovalRestoresPublishedResolution(t *testing.T) {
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

	// The layer rename fails after the staged manifest has been published.
	keep, err := publishDirectoryEdit(dir, stage, "missing-layer", original, replacement)
	if keep || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("publishDirectoryEdit: keep stage = %t, error = %v", keep, err)
	}
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged manifest should have been moved into place: %v", err)
	}
	if err := original.checkCurrent(path); err != nil {
		t.Fatalf("original resolution was not restored: %v", err)
	}
}
