package bundlegen

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLifecycleInstallsNewResolutionByRename(t *testing.T) {
	root := openLifecycleTestRoot(t, t.TempDir())
	stage, err := makeStagingDirectory(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stage, resolutionName)
	const manifest = "version: 1\n"
	if err := root.WriteFile(staged, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := (resolutionFile{}).publish(root, staged); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the rename left the staged manifest: %v", err)
	}
	if got, err := root.ReadFile(resolutionName); err != nil || string(got) != manifest {
		t.Errorf("published manifest = %q, %v", got, err)
	}
}
