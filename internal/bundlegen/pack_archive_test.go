package bundlegen

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

func TestPackPreservesWindowsPathOrder(t *testing.T) {
	descriptors := bundletest.FDSBytes(t)
	dir := bundletest.MultiDir(t,
		bundletest.Layer{Name: "1.0.0", Descriptors: descriptors, OpenAPI: bundletest.ValidOpenAPI,
			Versions: strings.ReplaceAll(bundletest.ValidVersions, "2024-11", "1.0.0")},
		bundletest.Layer{Name: "1.0.0-rc.1", Descriptors: descriptors, OpenAPI: bundletest.ValidOpenAPI,
			Versions: strings.ReplaceAll(bundletest.ValidVersions, "2024-11", "1.0.0-rc.1")},
	)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var archive bytes.Buffer
	err = bundle.ReadDirectorySnapshot(root, func(view bundle.DirectorySnapshot) error {
		tw := tar.NewWriter(&archive)
		if err := writeDir(tw, view, ".", &packState{directorySuffix: `\`}); err != nil {
			return err
		}
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	reader := tar.NewReader(&archive)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
	if !slices.IsSortedFunc(names, func(a, b string) int {
		return strings.Compare(strings.ReplaceAll(a, "/", `\`), strings.ReplaceAll(b, "/", `\`))
	}) {
		t.Errorf("archive members are out of Windows path order: %v", names)
	}
}

func TestPackUsesValidatedManifestContents(t *testing.T) {
	dir := bundletest.Dir(t, "")
	const original = "version: 1\n# original\n"
	bundletest.WriteResolution(t, dir, original)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var archive bytes.Buffer
	err = bundle.ReadDirectorySnapshot(root, func(view bundle.DirectorySnapshot) error {
		tw := tar.NewWriter(&archive)
		if err := os.WriteFile(filepath.Join(dir, "resolution.yaml"), []byte("version: 2\n# modified\n"), 0o644); err != nil {
			return err
		}
		if err := writeDir(tw, view, ".", &packState{}); err != nil {
			return err
		}
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&archive)
	for {
		header, err := tr.Next()
		if err != nil {
			t.Fatal(err)
		}
		if header.Name != "resolution.yaml" {
			continue
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != original {
			t.Errorf("packed manifest = %q, want the revision validated before packing", raw)
		}
		break
	}
}

func TestPackUsesValidatedLayerContents(t *testing.T) {
	dir := bundletest.Dir(t, "")
	const name = "2024-11/versions.yaml"
	path := filepath.Join(dir, filepath.FromSlash(name))
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var archive bytes.Buffer
	err = bundle.ReadDirectorySnapshot(root, func(view bundle.DirectorySnapshot) error {
		if err := os.WriteFile(path, []byte("version: 2\n"), 0o644); err != nil {
			return err
		}
		tw := tar.NewWriter(&archive)
		if err := writeDir(tw, view, ".", &packState{}); err != nil {
			return err
		}
		return tw.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&archive)
	for {
		header, err := tr.Next()
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == name {
			got, err := io.ReadAll(tr)
			if err != nil || !bytes.Equal(got, original) {
				t.Fatalf("packed layer manifest differs from the validated bytes: %v", err)
			}
			break
		}
	}
}

func TestPackRejectsReplacedListedManifest(t *testing.T) {
	dir := bundletest.Dir(t, "")
	bundletest.WriteResolution(t, dir, "version: 1\n# original\n")
	const manifest = "resolution.yaml"
	replacement := filepath.Join(dir, bundle.TemporaryEntryPrefix+"manifest")
	if err := os.WriteFile(replacement, []byte("version: 1\n# replaced\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = bundle.ReadDirectorySnapshot(root, func(view bundle.DirectorySnapshot) error {
		// The first tar write occurs after listing the root and before opening
		// the manifest, which sorts after the layers.
		var replaced bool
		tw := tar.NewWriter(archiveWriterFunc(func(data []byte) (int, error) {
			if !replaced {
				if err := os.Rename(replacement, filepath.Join(dir, manifest)); err != nil {
					return 0, err
				}
				replaced = true
			}
			return io.Discard.Write(data)
		}))
		return writeDir(tw, view, ".", &packState{})
	})
	if err == nil || !strings.Contains(err.Error(), "resolution.yaml changed while packing") {
		t.Fatalf("packing returned %v, want a changed manifest error", err)
	}
}

func TestPackRejectsDisappearedValidatedLayer(t *testing.T) {
	descriptors := bundletest.FDSBytes(t)
	dir := bundletest.MultiDir(t,
		bundletest.Layer{Name: "2024-11", Descriptors: descriptors, OpenAPI: bundletest.ValidOpenAPI,
			Versions: bundletest.ValidVersions},
		bundletest.Layer{Name: "2024-12", Descriptors: descriptors, OpenAPI: bundletest.ValidOpenAPI,
			Versions: strings.ReplaceAll(bundletest.ValidVersions, "2024-11", "2024-12")},
	)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = bundle.ReadDirectorySnapshot(root, func(view bundle.DirectorySnapshot) error {
		if err := root.Rename("2024-12", bundle.TemporaryEntryPrefix+"moved-layer"); err != nil {
			t.Fatal(err)
		}
		return writeDir(tar.NewWriter(io.Discard), view, ".", &packState{})
	})
	if !errors.Is(err, bundle.ErrDirectoryChanged) {
		t.Fatalf("packing returned %v, want a directory change error", err)
	}
}

func TestPackRejectsReplacedListedLayerFile(t *testing.T) {
	dir := bundletest.Dir(t, "")
	const name = "2024-11/zz-notes.txt"
	extra := filepath.Join(dir, filepath.FromSlash(name))
	replacement := filepath.Join(dir, bundle.TemporaryEntryPrefix+"notes")
	for path, contents := range map[string]string{extra: "first", replacement: "second"} {
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = bundle.ReadDirectorySnapshot(root, func(view bundle.DirectorySnapshot) error {
		// The ancillary file follows the validated files within the same
		// layer listing. It has no separately cached validation identity.
		var replaced bool
		tw := tar.NewWriter(archiveWriterFunc(func(data []byte) (int, error) {
			if !replaced {
				if err := os.Rename(replacement, extra); err != nil {
					return 0, err
				}
				replaced = true
			}
			return io.Discard.Write(data)
		}))
		return writeDir(tw, view, ".", &packState{})
	})
	if err == nil || !strings.Contains(err.Error(), name+" changed while packing") {
		t.Fatalf("packing returned %v, want a changed layer file error", err)
	}
}

type archiveWriterFunc func([]byte) (int, error)

func (write archiveWriterFunc) Write(data []byte) (int, error) { return write(data) }
