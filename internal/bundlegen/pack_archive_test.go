package bundlegen

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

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

type archiveWriterFunc func([]byte) (int, error)

func (write archiveWriterFunc) Write(data []byte) (int, error) { return write(data) }
