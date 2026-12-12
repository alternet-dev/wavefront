package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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
		if _, err := resolveVolumeLink(target, root); !errors.Is(err, fs.ErrInvalid) {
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
		if got, err := resolveVolumeLink(filepath.Join(alias, "current.yaml"), root); err != nil || got != file {
			t.Errorf("resolve local alias: got %q, %v, want %q", got, err, file)
		}
	}
}

func TestDirectoryReadPinsManifestBeforeLock(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(t.TempDir(), "current")
	file := filepath.Join(dir, "routes.yaml")
	if err := os.WriteFile(file, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, alias); err != nil {
		t.Skipf("cannot create bundle alias: %v", err)
	}
	if err := os.Symlink(file, filepath.Join(dir, fileResolution)); err != nil {
		t.Fatal(err)
	}
	next := t.TempDir()
	switchAfterOpen := func(name string, read func(fs.FS) error) error {
		return readLockedDirectory(name, func(source fs.FS) error {
			if err := os.Remove(alias); err != nil {
				return err
			}
			if err := os.Symlink(next, alias); err != nil {
				return err
			}
			return read(source)
		})
	}
	err := readDirectorySource(alias, switchAfterOpen, func(s bundleSource) error {
		got, err := s.readFile(fileResolution)
		if err == nil && string(got) != "original" {
			t.Errorf("manifest = %q, want original", got)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDirectoryReadManifestWithDifferentCase(t *testing.T) {
	parent := t.TempDir()
	dir, alternate := filepath.Join(parent, "Bundle"), filepath.Join(parent, "bundle")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// On a case-sensitive filesystem both spellings can name independent bundles.
	err := os.Mkdir(alternate, 0o700)
	same := errors.Is(err, fs.ErrExist)
	if err != nil && !same {
		t.Fatal(err)
	}
	if same && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("alternate-case manifest paths are supported on Darwin and Windows")
	}
	route := filepath.Join(alternate, "routes.yaml")
	if err := os.WriteFile(route, []byte("linked"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(route, filepath.Join(dir, fileResolution)); err != nil {
		t.Skipf("cannot create manifest link: %v", err)
	}
	got, err := ReadFile(dir, fileResolution)
	if same && (err != nil || string(got) != "linked") {
		t.Fatalf("manifest = %q, %v, want linked", got, err)
	}
	if !same && (err == nil || errors.Is(err, fs.ErrNotExist)) {
		t.Fatalf("link to distinct bundle = %q, %v, want a boundary error", got, err)
	}
}

func TestManifestLinkRootSeparator(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	const name = "routes.yaml"
	target := filepath.Join(dir, name)
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	links := manifestLinkRoot{dir: dir + string(filepath.Separator), volume: filepath.VolumeName(dir)}
	if got, err := links.relativeManifestLink(pinned, target); err != nil || got != name {
		t.Errorf("manifest relative to root with separator = %q, %v, want %q", got, err, name)
	}
}

func TestManifestLinkThroughConfiguredVolume(t *testing.T) {
	// Model the two drive roots with disjoint directories on any host.
	configured, canonical := t.TempDir(), t.TempDir()
	release := filepath.Join(canonical, "release")
	if err := os.Mkdir(release, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(configured, "current")
	if err := os.Symlink(release, alias); err != nil {
		t.Skipf("cannot create bundle alias: %v", err)
	}
	if err := os.WriteFile(filepath.Join(release, "routes.yaml"), []byte("linked"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(alias, "routes.yaml"), filepath.Join(release, fileResolution)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(release)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	links := manifestLinkRoot{dir: release, volume: canonical, configuredVolume: configured}
	source := directorySource{FS: root.FS(), links: links}
	if got, err := source.readFile(fileResolution); err != nil || string(got) != "linked" {
		t.Errorf("manifest = %q, %v, want linked", got, err)
	}

	outside := filepath.Join(t.TempDir(), "routes.yaml")
	if err := os.Symlink(outside, filepath.Join(release, "outside")); err != nil {
		t.Fatal(err)
	}
	pinned, err := root.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := links.relativeManifestLink(pinned, filepath.Join(alias, "outside")); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("link beyond bundle volumes = %v, want fs.ErrInvalid", err)
	}
}
