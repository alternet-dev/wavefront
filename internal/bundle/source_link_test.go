package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestManifestLinkStaysOnBundleVolume(t *testing.T) {
	// Use a temporary directory as the volume boundary. Both link targets
	// are local fixtures, and the test needs no network filesystem.
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	outside := filepath.Join(t.TempDir(), "missing")
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(outside, alias); err != nil {
		t.Skipf("creating a symbolic link requires filesystem support: %v", err)
	}
	for _, target := range []string{outside, filepath.Join(alias, "routes.yaml")} {
		if _, err := resolveVolumeLink(root, target); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("resolve %s: %v, want rejection at the volume boundary", target, err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "routes"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "routes", "current.yaml")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"routes", filepath.Join(dir, "routes")} {
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(link, alias); err != nil {
			t.Fatal(err)
		}
		if got, err := resolveVolumeLink(root, filepath.Join(alias, "current.yaml")); err != nil || got != file {
			t.Errorf("resolve local alias: got %q, %v, want %q", got, err, file)
		}
	}
}
