package bundlegen

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/alternet-dev/wavefront/internal/bundle"
)

const resolutionName = "resolution.yaml"

// Retire appends a transform override targeting the immediate newer layer.
func Retire(bundleDir, version string) error {
	unlock, err := lockBundleForEdit(bundleDir)
	if err != nil {
		return err
	}
	defer unlock()

	layers, err := bundle.DirectoryLayers(bundleDir)
	if err != nil {
		return err
	}
	index := slices.Index(layers, version)
	if index < 0 {
		return fmt.Errorf("version %q is not a layer in the bundle", version)
	}
	if index == len(layers)-1 {
		return fmt.Errorf("refusing to retire the current version %q", version)
	}

	resolution, err := readResolution(bundleDir)
	if err != nil {
		return err
	}
	raw, err := bundle.ResolutionForRetirement(resolution.data, version, layers[index+1])
	if err != nil {
		return err
	}
	return resolution.apply(bundleDir, "", raw)
}

// Remove deletes the oldest layer and its overrides, provided at least one
// layer remains and no remaining transform targets the removed version.
func Remove(bundleDir, version string) error {
	unlock, err := lockBundleForEdit(bundleDir)
	if err != nil {
		return err
	}
	defer unlock()

	layers, err := bundle.DirectoryLayers(bundleDir)
	if err != nil {
		return err
	}
	if len(layers) < 2 {
		return fmt.Errorf("refusing to remove %q: a bundle must keep at least one layer", version)
	}
	if version != layers[0] {
		return fmt.Errorf("refusing to remove %q: only the oldest layer (%q) may be removed", version, layers[0])
	}

	resolution, err := readResolution(bundleDir)
	if err != nil {
		return err
	}
	raw, err := bundle.ResolutionWithoutVersion(resolution.data, version)
	if err != nil {
		return err
	}
	return resolution.apply(bundleDir, version, raw)
}

type resolutionFile struct {
	data []byte
	info fs.FileInfo
}

func snapshotResolution(path string) (resolutionFile, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return resolutionFile{}, nil
	}
	if err != nil {
		return resolutionFile{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return resolutionFile{}, err
	}
	data, err := io.ReadAll(file)
	return resolutionFile{data, info}, err
}

func (r resolutionFile) checkCurrent(path string) error {
	current, err := snapshotResolution(path)
	if err != nil {
		return fmt.Errorf("recheck resolution.yaml: %w", err)
	}
	if r.info == nil && current.info == nil {
		return nil
	}
	if r.info != nil && current.info != nil && os.SameFile(r.info, current.info) &&
		r.info.Mode() == current.info.Mode() && r.info.ModTime().Equal(current.info.ModTime()) &&
		sameOwner(r.info, current.info) && bytes.Equal(r.data, current.data) {
		return nil
	}
	return errors.New("resolution.yaml changed during the bundle edit; retry with the current file")
}

func readResolution(dir string) (resolutionFile, error) {
	original, err := snapshotResolution(filepath.Join(dir, resolutionName))
	if err != nil {
		return resolutionFile{}, fmt.Errorf("read resolution.yaml: %w", err)
	}
	return original, nil
}

func (r resolutionFile) apply(dir, removedLayer string, raw []byte) (err error) {
	if err := bundle.ValidateDirectoryEdit(dir, raw, removedLayer); err != nil {
		return err
	}

	stage, err := makeStagingDirectory(dir)
	if err != nil {
		return fmt.Errorf("stage bundle edit: %w", err)
	}
	keepStage := false
	recordedRemoval := false
	defer func() {
		if !keepStage {
			err = errors.Join(err, cleanStage(stage))
			if recordedRemoval {
				err = errors.Join(err, bundle.ClearRemovalRecord(stage))
			}
		}
	}()
	var replacement resolutionFile
	if raw != nil {
		replacement, err = r.stage(filepath.Join(stage, resolutionName), raw)
		if err != nil {
			return err
		}
		if removedLayer != "" {
			if err := bundle.StageRemoval(stage, removedLayer, r.data, replacement.data); err != nil {
				return fmt.Errorf("record staged removal: %w", err)
			}
			recordedRemoval = true
			// A read-only runtime may run under a different user. The staged
			// manifest keeps the permissions of the original manifest.
			if err := os.Chmod(stage, 0o755); err != nil {
				return fmt.Errorf("make staged removal available to readers: %w", err)
			}
		}
	}
	keepStage, err = publishDirectoryEdit(dir, stage, removedLayer, r, replacement)
	return err
}

func (r resolutionFile) stage(path string, raw []byte) (resolutionFile, error) {
	mode := fs.FileMode(0o644)
	if r.info != nil {
		mode = 0o600
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return resolutionFile{}, fmt.Errorf("create staged resolution.yaml: %w", err)
	}
	defer file.Close()
	if _, err := file.Write(raw); err != nil {
		return resolutionFile{}, fmt.Errorf("write staged resolution.yaml: %w", err)
	}
	if r.info != nil {
		if err := preserveOwner(file, r.info); err != nil {
			return resolutionFile{}, fmt.Errorf("preserve resolution.yaml owner and group: %w", err)
		}
		if err := file.Chmod(r.info.Mode()); err != nil {
			return resolutionFile{}, fmt.Errorf("preserve resolution.yaml permissions: %w", err)
		}
	}
	info, err := file.Stat()
	if err != nil {
		return resolutionFile{}, fmt.Errorf("stat staged resolution.yaml: %w", err)
	}
	if err := file.Close(); err != nil {
		return resolutionFile{}, fmt.Errorf("close staged resolution.yaml: %w", err)
	}
	return resolutionFile{raw, info}, nil
}

// publishDirectoryEdit keeps staging on disk if restoring the moved layer fails.
func publishDirectoryEdit(dir, stage, removedLayer string, original, replacement resolutionFile) (bool, error) {
	path := filepath.Join(dir, resolutionName)
	if err := original.checkCurrent(path); err != nil {
		return false, err
	}
	if removedLayer == "" {
		if err := os.Rename(filepath.Join(stage, resolutionName), path); err != nil {
			return false, fmt.Errorf("publish resolution.yaml: %w", err)
		}
		return false, nil
	}
	liveLayer, stagedLayer := filepath.Join(dir, removedLayer), filepath.Join(stage, "layer")
	if err := os.Rename(liveLayer, stagedLayer); err != nil {
		return false, fmt.Errorf("move removed layer %q into staging: %w", removedLayer, err)
	}
	if replacement.info == nil {
		return false, nil
	}
	// The moved layer activates the staged manifest for directory readers.
	// Keep a concurrent operator save and restore the layer on failure.
	err := original.checkCurrent(path)
	if err == nil {
		err = os.Rename(filepath.Join(stage, resolutionName), path)
		if err == nil {
			return false, nil
		}
		err = fmt.Errorf("publish resolution.yaml: %w", err)
	}
	if restoreErr := os.Rename(stagedLayer, liveLayer); restoreErr != nil {
		return true, errors.Join(err, fmt.Errorf("restore layer %q from %s: %w", removedLayer, stage, restoreErr))
	}
	return false, err
}

// lockBundleForEdit restores an interrupted removal before starting a new edit.
func lockBundleForEdit(dir string) (func(), error) {
	unlock, err := bundle.LockDirectoryForEdit(dir)
	if err != nil {
		return nil, err
	}
	pending, err := bundle.PendingDirectoryRemoval(dir)
	if err == nil && pending != nil {
		stage := filepath.Join(dir, pending.Stage)
		if err = os.Rename(filepath.Join(stage, "layer"), filepath.Join(dir, pending.Version)); err == nil {
			err = errors.Join(cleanStage(stage), bundle.ClearRemovalRecord(stage))
		}
	}
	if err != nil {
		unlock()
		return nil, fmt.Errorf("recover interrupted bundle removal: %w", err)
	}
	return unlock, nil
}

func replaceLayer(staged, live string, exchange func(string, string) error) (bool, error) {
	if err := exchange(staged, live); err == nil {
		return false, nil
	}
	backup := filepath.Join(filepath.Dir(staged), "previous-layer")
	if err := os.Rename(live, backup); err != nil {
		return false, fmt.Errorf("move existing layer %q into staging: %w", filepath.Base(live), err)
	}
	if err := os.Rename(staged, live); err != nil {
		err = fmt.Errorf("publish replacement layer %q: %w", filepath.Base(live), err)
		if restoreErr := os.Rename(backup, live); restoreErr != nil {
			return true, errors.Join(err, fmt.Errorf("restore layer from %s: %w", backup, restoreErr))
		}
		return false, err
	}
	return false, nil
}

func makeStagingDirectory(bundleDir string) (string, error) {
	dir := filepath.Join(bundleDir, bundle.StagingDirectoryPrefix+rand.Text())
	return dir, os.Mkdir(dir, 0o700)
}

func cleanStage(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clean up bundle staging directory %s: %w", dir, err)
	}
	return nil
}
