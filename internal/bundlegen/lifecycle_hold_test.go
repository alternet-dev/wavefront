package bundlegen

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

const (
	heldRoute        = "/v3/echo"
	heldUpdatedRoute = "/v3/updated"
	heldResolution   = `version: 1
overrides:
  - contract_version: 1.0.0
    route: {target: legacy}
  - contract_version: 2.0.0
    route: {target: current}
`
)

// heldBundle returns a bundle whose portable edit lock is held, as it is
// while an editor runs and after one is killed. The stage holds a complete
// replacement for layer 1.0.0.
func heldBundle(t *testing.T) (dir, stage string) {
	t.Helper()
	layer := func(name, version, route string) bundletest.Layer {
		versions := strings.NewReplacer("2024-11", version, heldRoute, route).Replace(bundletest.ValidVersions)
		return bundletest.Layer{Name: name, Descriptors: bundletest.FDSBytes(t), OpenAPI: bundletest.ValidOpenAPI, Versions: versions}
	}
	const stageName = bundle.StagingDirectoryPrefix + "held"
	dir = bundletest.MultiDir(t,
		layer("1.0.0", "1.0.0", heldRoute),
		layer("2.0.0", "2.0.0", heldRoute),
		layer(filepath.Join(stageName, "layer"), "1.0.0", heldUpdatedRoute),
	)
	bundletest.WriteResolution(t, dir, heldResolution)
	lock := filepath.Join(dir, bundle.TemporaryEntryPrefix+"edit-lock")
	if err := os.MkdirAll(filepath.Join(lock, "held"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"generation", filepath.Join("held", "generation")} {
		if err := os.WriteFile(filepath.Join(lock, name), []byte("editor"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, filepath.Join(dir, stageName)
}

func TestLifecycleReadsAfterEditorDies(t *testing.T) {
	revised, err := bundle.ResolutionWithoutVersion([]byte(heldResolution), "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	moveAside := func(dir, stage string) error {
		return errors.Join(
			bundle.StageReplacement(openLifecycleTestRoot(t, dir), filepath.Base(stage), "1.0.0"),
			os.Rename(filepath.Join(dir, "1.0.0"), filepath.Join(stage, bundle.PreviousLayerDirectory)),
		)
	}
	for _, tc := range []struct {
		name       string
		interrupt  func(dir, stage string) error
		route      string
		resolution string
	}{
		{"before changing the bundle", func(string, string) error { return nil }, heldRoute, heldResolution},
		{"with the replaced layer moved aside", moveAside, heldRoute, heldResolution},
		{"with the replacement installed", func(dir, stage string) error {
			return errors.Join(moveAside(dir, stage), os.Rename(filepath.Join(stage, "layer"), filepath.Join(dir, "1.0.0")))
		}, heldUpdatedRoute, heldResolution},
		{"with the removed layer moved aside", func(dir, stage string) error {
			return errors.Join(
				os.RemoveAll(filepath.Join(stage, "layer")),
				os.WriteFile(filepath.Join(stage, resolutionName), revised, 0o644),
				bundle.StageRemoval(openLifecycleTestRoot(t, dir), filepath.Base(stage), "1.0.0", []byte(heldResolution), revised),
				os.Rename(filepath.Join(dir, "1.0.0"), filepath.Join(stage, "layer")),
			)
		}, "", string(revised)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, stage := heldBundle(t)
			if err := tc.interrupt(dir, stage); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(t.TempDir(), "bundle.tar.gz")
			sources := []string{dir}
			if err := Pack(dir, archive); err != nil {
				t.Errorf("Pack: %v", err)
			} else {
				sources = append(sources, archive)
			}
			for _, source := range sources {
				if raw, err := bundle.ReadFile(source, resolutionName); err != nil || string(raw) != tc.resolution {
					t.Errorf("ReadFile(%s) = %q, %v, want %q", source, raw, err, tc.resolution)
				}
				b, err := bundle.Load(source)
				if err != nil {
					t.Errorf("Load: %v", err)
					continue
				}
				for _, route := range []string{heldRoute, heldUpdatedRoute} {
					if _, ok := b.Lookup(route, "POST", "1.0.0"); ok != (route == tc.route) {
						t.Errorf("%s binds %s for 1.0.0 = %t", source, route, ok)
					}
				}
				if c, ok := b.Lookup(heldRoute, "POST", "2.0.0"); !ok || c.Target() != "current" {
					t.Errorf("%s lost the route for 2.0.0", source)
				}
			}
		})
	}
}

func TestLifecycleReadDuringHeldEdit(t *testing.T) {
	noExchange := func(*os.Root, string, string) error { return errors.New("directory exchange unavailable") }
	edit := func(removedLayer string, change func([]byte) ([]byte, error)) func(string, string) error {
		return func(dir, _ string) error {
			root := openLifecycleTestRoot(t, dir)
			resolution, err := readResolution(root)
			if err != nil {
				return err
			}
			raw, err := change(resolution.data)
			if err != nil {
				return err
			}
			return resolution.apply(root, removedLayer, raw)
		}
	}
	// Publishing from an empty stage fails and restores the moved layer, so
	// the bundle root looks the same before and after the read.
	wantMissing := func(err error) error {
		if !errors.Is(err, os.ErrNotExist) {
			return errors.Join(errors.New("expected publication to fail"), err)
		}
		return nil
	}
	for _, tc := range []struct {
		name    string
		edit    func(dir, stage string) error
		changed bool
	}{
		{"idle", func(string, string) error { return nil }, false},
		{"exchanged layer", func(dir, stage string) error {
			live, staged, spare := filepath.Join(dir, "1.0.0"), filepath.Join(stage, "layer"), filepath.Join(stage, "spare")
			return errors.Join(os.Rename(live, spare), os.Rename(staged, live), os.Rename(spare, staged))
		}, true},
		{"replaced layer", func(dir, stage string) error {
			root := openLifecycleTestRoot(t, dir)
			stage = filepath.Base(stage)
			_, err := replaceLayer(root, filepath.Join(stage, "layer"), "1.0.0", noExchange)
			return err
		}, true},
		{"restored replacement", func(dir, _ string) error {
			root := openLifecycleTestRoot(t, dir)
			stage, err := makeStagingDirectory(root, ".")
			if err != nil {
				return err
			}
			_, err = replaceLayer(root, filepath.Join(stage, "layer"), "1.0.0", noExchange)
			return errors.Join(wantMissing(err), finishReplacement(root, stage, bundle.ReplacementBackupPath(stage)))
		}, true},
		{"retirement", edit("", func(raw []byte) ([]byte, error) {
			return []byte(strings.Replace(string(raw), "legacy", "newest", 1)), nil
		}), true},
		{"removal", edit("1.0.0", func(raw []byte) ([]byte, error) {
			return bundle.ResolutionWithoutVersion(raw, "1.0.0")
		}), true},
		{"restored removal", func(dir, _ string) error {
			root := openLifecycleTestRoot(t, dir)
			original, err := readResolution(root)
			if err != nil {
				return err
			}
			stage, err := makeStagingDirectory(root, ".")
			if err != nil {
				return err
			}
			_, err = publishDirectoryEdit(root, stage, "1.0.0", original, original)
			return errors.Join(wantMissing(err), cleanStage(root, stage))
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// An edit can also make the read itself fail by moving a file.
			for _, readErr := range []error{nil, os.ErrNotExist} {
				dir, stage := heldBundle(t)
				started := false
				err := bundle.ReadDirectory(dir, func(fs.FS) error {
					started = true
					if err := tc.edit(dir, stage); err != nil {
						t.Fatal(err)
					}
					return readErr
				})
				if !started {
					t.Fatalf("the hold blocked the read: %v", err)
				}
				if tc.changed && (err == nil || !strings.Contains(err.Error(), "retry")) {
					t.Errorf("read returning %v during the edit: %v, want a retry", readErr, err)
				}
				if !tc.changed && !errors.Is(err, readErr) {
					t.Errorf("read returning %v while the editor was idle: %v", readErr, err)
				}
			}
		})
	}
}
