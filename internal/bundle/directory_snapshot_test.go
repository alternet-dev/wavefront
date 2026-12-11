package bundle_test

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

func TestDirectorySnapshotExposesLogicalEntries(t *testing.T) {
	dir := bundletest.Dir(t, "")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const old, kept = "2024-10", "2024-11"
	const original = `version: 1
overrides:
  - contract_version: 2024-10
    route: {target: legacy}
  - contract_version: 2024-11
    route: {target: current}
`
	const revised = `version: 1
overrides:
  - contract_version: 2024-11
    route: {target: current}
`
	bundletest.WriteResolution(t, dir, original)
	removal := filepath.Join(dir, bundle.StagingDirectoryPrefix+"removal")
	if err := os.MkdirAll(filepath.Join(removal, "layer"), 0o755); err != nil {
		t.Fatal(err)
	}
	bundletest.WriteResolution(t, removal, revised)
	if err := bundle.StageRemoval(root, filepath.Base(removal), old, []byte(original), []byte(revised)); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, bundle.StagingDirectoryPrefix+"replacement")
	if err := os.Mkdir(replacement, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := bundle.StageReplacement(root, filepath.Base(replacement), kept); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, kept), filepath.Join(replacement, bundle.PreviousLayerDirectory)); err != nil {
		t.Fatal(err)
	}
	if err := bundle.ReadDirectorySnapshot(root, func(view bundle.DirectorySnapshot) error {
		entries, err := view.ReadDir(".")
		if err != nil {
			return err
		}
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		if !slices.Equal(names, []string{kept, "resolution.yaml"}) {
			t.Errorf("root entries = %v, want the logical layer and manifest", names)
		}
		for name, want := range map[string]string{kept + "/versions.yaml": bundletest.ValidVersions, "resolution.yaml": revised} {
			files, err := view.ReadDir(path.Dir(name))
			if err != nil {
				return err
			}
			index := slices.IndexFunc(files, func(entry fs.DirEntry) bool { return entry.Name() == path.Base(name) })
			if index < 0 {
				t.Fatalf("%s is missing from the snapshot listing", name)
			}
			file, err := view.OpenFile(name, files[index])
			if err != nil {
				return err
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil {
				return err
			}
			raw, err := io.ReadAll(file)
			if err != nil {
				return err
			}
			if string(raw) != want || info.Size() != int64(len(want)) {
				t.Errorf("%s does not expose the logical content and size", name)
			}
		}
		for _, name := range []string{old, filepath.Base(removal), filepath.Base(replacement)} {
			if _, err := view.ReadDir(name); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("ReadDir(%q) = %v, want a missing logical entry", name, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
