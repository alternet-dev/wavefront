package bundlegen

import (
	"bytes"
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

var errResolutionChanged = errors.New("resolution.yaml changed during the bundle edit; retry with the current file")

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
	if !slices.Contains(layers, version) {
		return fmt.Errorf("version %q is not a layer in the bundle", version)
	}
	next, err := bundle.NextVersion(layers, version)
	if err != nil {
		return err
	}
	if next == "" {
		return fmt.Errorf("refusing to retire the current version %q", version)
	}

	resolution, err := readResolution(bundleDir)
	if err != nil {
		return err
	}
	raw, err := bundle.ResolutionForRetirement(resolution.data, version, next)
	if err != nil {
		return err
	}
	if err := bundle.ValidateDirectoryEdit(bundleDir, raw, ""); err != nil {
		return err
	}
	return resolution.apply(bundleDir, "", raw)
}

// Remove deletes the oldest layer and its overrides, provided at least one
// layer remains and no remaining transform targets the removed version.
func Remove(bundleDir, version string) error {
	unlock, err := bundle.LockDirectoryForEdit(bundleDir)
	if err != nil {
		return err
	}
	defer unlock()

	pending, abandoned, err := bundle.DirectoryRemovalRecovery(bundleDir)
	if err != nil {
		return fmt.Errorf("inspect interrupted bundle removal: %w", err)
	}
	if pending != nil && pending.Version == version {
		return recoverDirectoryEdits(bundleDir, pending, abandoned)
	}

	layers, err := bundle.DirectoryLayers(bundleDir)
	if err != nil {
		return err
	}
	if len(layers) < 2 {
		return fmt.Errorf("refusing to remove %q: a bundle must keep at least one layer", version)
	}
	if !slices.Contains(layers, version) {
		return fmt.Errorf("version %q is not a layer in the bundle", version)
	}
	for _, layer := range layers {
		if layer == version {
			continue
		}
		switch order := bundle.CompareVersions(layer, version); {
		case order < 0:
			return fmt.Errorf("refusing to remove %q: only the oldest layer may be removed, and %q is older", version, layer)
		case order == 0:
			return fmt.Errorf("refusing to remove %q: only the oldest layer may be removed, and %q has equal precedence", version, layer)
		}
	}

	resolution, err := readResolution(bundleDir)
	if err != nil {
		return err
	}
	logical := resolution.data
	if pending != nil && !pending.Published {
		if !pending.MatchesOriginalResolution(resolution.data) {
			return errResolutionChanged
		}
		logical = pending.Resolution
	}
	raw, err := bundle.ResolutionWithoutVersion(logical, version)
	if err != nil {
		return err
	}
	if err := bundle.ValidateDirectoryEdit(bundleDir, raw, version); err != nil {
		return err
	}
	path := filepath.Join(bundleDir, resolutionName)
	if err := resolution.checkCurrent(path); err != nil {
		return err
	}
	if raw != nil {
		if err := resolution.checkWritable(path); err != nil {
			return err
		}
	}
	// A refused removal leaves earlier recovery state available for rollback.
	if err := recoverDirectoryEdits(bundleDir, pending, abandoned); err != nil {
		return err
	}
	if pending != nil && !pending.Published {
		resolution, err = readResolution(bundleDir)
		if err != nil {
			return err
		}
		if !bytes.Equal(resolution.data, logical) {
			return errResolutionChanged
		}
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
	return errResolutionChanged
}

func readResolution(dir string) (resolutionFile, error) {
	original, err := snapshotResolution(filepath.Join(dir, resolutionName))
	if err != nil {
		return resolutionFile{}, fmt.Errorf("read resolution.yaml: %w", err)
	}
	return original, nil
}

func (r resolutionFile) checkWritable(path string) error {
	if r.info == nil {
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open resolution.yaml for writing: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat resolution.yaml: %w", err)
	}
	if !os.SameFile(r.info, info) {
		return errResolutionChanged
	}
	return nil
}

func (r resolutionFile) apply(dir, removedLayer string, raw []byte) (err error) {
	stage, err := makeStagingDirectory(dir)
	if err != nil {
		return fmt.Errorf("stage bundle edit: %w", err)
	}
	keepStage := false
	recordedRemoval := false
	defer func() {
		if keepStage {
			return
		}
		if recordedRemoval {
			err = errors.Join(err, finishRemoval(stage))
		} else {
			err = errors.Join(err, cleanStage(stage))
		}
	}()
	var replacement resolutionFile
	if raw != nil {
		replacement, err = r.stage(filepath.Join(stage, resolutionName), raw)
		if err != nil {
			return err
		}
	}
	if removedLayer != "" {
		// The staged manifest retains the permissions of the original.
		if err := os.Chmod(stage, 0o755); err != nil {
			return fmt.Errorf("make staged removal available to readers: %w", err)
		}
		if err := bundle.StageRemoval(stage, removedLayer, r.data, replacement.data); err != nil {
			return fmt.Errorf("record staged removal: %w", err)
		}
		recordedRemoval = true
	}
	keepStage, err = publishDirectoryEdit(dir, stage, removedLayer, r, replacement)
	return err
}

// finishRemoval deletes the stage before its record, so the next edit can
// still find a stage that was not fully deleted.
func finishRemoval(stage string) error {
	if err := os.RemoveAll(filepath.Join(stage, "layer")); err != nil {
		return fmt.Errorf("clean up removed layer in %s: %w", stage, err)
	}
	if err := cleanStage(stage); err != nil {
		return err
	}
	return bundle.ClearRemovalRecord(stage)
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
	if replacement.info != nil {
		if err := original.checkWritable(path); err != nil {
			return false, err
		}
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
	// The moved layer activates the staged manifest for directory readers.
	// Keep a concurrent operator save and restore the layer on failure.
	err := original.checkCurrent(path)
	if err == nil {
		if replacement.info == nil {
			return false, nil
		}
		err = os.Rename(filepath.Join(stage, resolutionName), path)
		if err == nil {
			return false, nil
		}
		err = fmt.Errorf("publish resolution.yaml: %w", err)
	}
	if restoreErr := bundle.RestoreLayer(stagedLayer, liveLayer); restoreErr != nil {
		return true, errors.Join(err, fmt.Errorf("restore layer %q from %s: %w", removedLayer, stage, restoreErr))
	}
	return false, err
}

// lockBundleForEdit acquires the lock and recovers interrupted edits.
func lockBundleForEdit(dir string) (func(), error) {
	unlock, err := bundle.LockDirectoryForEdit(dir)
	if err != nil {
		return nil, err
	}
	pending, abandoned, err := bundle.DirectoryRemovalRecovery(dir)
	if err == nil {
		err = recoverDirectoryEdits(dir, pending, abandoned)
	}
	if err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func recoverDirectoryEdits(dir string, pending *bundle.PendingRemoval, abandoned []string) error {
	if err := recoverRemoval(dir, pending, abandoned); err != nil {
		return fmt.Errorf("recover interrupted bundle removal: %w", err)
	}
	if err := recoverReplacement(dir); err != nil {
		return fmt.Errorf("recover interrupted bundle replacement: %w", err)
	}
	return nil
}

func recoverRemoval(dir string, pending *bundle.PendingRemoval, abandoned []string) error {
	for _, name := range abandoned {
		if err := finishRemoval(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	if pending == nil {
		return nil
	}
	stage := filepath.Join(dir, pending.Stage)
	if err := bundle.ValidateDirectoryEdit(dir, pending.Resolution, pending.Version); err != nil {
		return err
	}
	if !pending.Published {
		if err := publishRecoveredRemoval(dir, stage, pending); err != nil {
			return err
		}
	}
	return finishRemoval(stage)
}

func publishRecoveredRemoval(dir, stage string, pending *bundle.PendingRemoval) (err error) {
	path := filepath.Join(dir, resolutionName)
	original, err := snapshotResolution(path)
	if err != nil {
		return err
	}
	if original.info == nil || !pending.MatchesOriginalResolution(original.data) {
		return fmt.Errorf("resolution.yaml changed during bundle removal in %q; restore the staged layer before retrying", stage)
	}
	if err := original.checkWritable(path); err != nil {
		return err
	}
	staged := filepath.Join(stage, resolutionName)
	replacement, err := snapshotResolution(staged)
	if err != nil {
		return err
	}
	if replacement.info == nil || !bytes.Equal(replacement.data, pending.Resolution) {
		return fmt.Errorf("staged resolution.yaml changed during bundle removal in %q; restore the staged layer before retrying", stage)
	}
	if original.info.Mode() != replacement.info.Mode() || !sameOwner(original.info, replacement.info) {
		// Refresh the staged file atomically so recovery can still find it
		// if this editor is interrupted before publishing it.
		tmp, stageErr := makeStagingDirectory(stage)
		if stageErr != nil {
			return fmt.Errorf("restage recovered resolution.yaml: %w", stageErr)
		}
		defer func() { err = errors.Join(err, cleanStage(tmp)) }()
		updated := filepath.Join(tmp, resolutionName)
		if _, err := original.stage(updated, replacement.data); err != nil {
			return err
		}
		if err := os.Rename(updated, staged); err != nil {
			return fmt.Errorf("refresh staged resolution.yaml: %w", err)
		}
	}
	if err := original.checkCurrent(path); err != nil {
		return err
	}
	if err := original.checkWritable(path); err != nil {
		return err
	}
	if err := os.Rename(staged, path); err != nil {
		return fmt.Errorf("publish resolution.yaml: %w", err)
	}
	return nil
}

func recoverReplacement(dir string) error {
	pending, err := bundle.PendingDirectoryReplacement(dir)
	if err != nil || pending == nil {
		return err
	}
	stage := filepath.Join(dir, pending.Stage)
	backup := filepath.Join(dir, filepath.FromSlash(pending.Backup))
	if !pending.Published {
		if err := os.Rename(backup, filepath.Join(dir, pending.Version)); err != nil {
			return err
		}
	}
	err = finishReplacement(stage, backup)
	if errors.Is(err, fs.ErrPermission) {
		// The live layer is complete. An editor who shares the bundle root
		// may leave reserved remnants they cannot delete.
		return bundle.ClearReplacementRecord(stage)
	}
	return err
}

func finishReplacement(stage, backup string) error {
	if err := os.RemoveAll(backup); err != nil {
		return fmt.Errorf("clean up previous layer at %s: %w", backup, err)
	}
	if err := bundle.ClearReplacementRecord(stage); err != nil {
		return err
	}
	return cleanStage(stage)
}

func replaceLayer(staged, live string, exchange func(string, string) error) (bool, error) {
	if err := exchange(staged, live); err == nil {
		return false, nil
	}
	stage := filepath.Dir(staged)
	if err := os.Chmod(stage, 0o755); err != nil {
		return false, fmt.Errorf("make staged replacement available to readers: %w", err)
	}
	if err := bundle.StageReplacement(stage, filepath.Base(live)); err != nil {
		return false, fmt.Errorf("record staged replacement: %w", err)
	}
	backup := bundle.ReplacementBackupPath(stage)
	if err := os.Rename(live, backup); err != nil {
		return false, fmt.Errorf("move existing layer %q into staging: %w", filepath.Base(live), err)
	}
	if err := os.Rename(staged, live); err != nil {
		err = fmt.Errorf("publish replacement layer %q: %w", filepath.Base(live), err)
		if restoreErr := bundle.RestoreLayer(backup, live); restoreErr != nil {
			return true, errors.Join(err, fmt.Errorf("restore layer from %s: %w", backup, restoreErr))
		}
		return false, err
	}
	return false, nil
}

func makeStagingDirectory(bundleDir string) (string, error) {
	return os.MkdirTemp(bundleDir, bundle.StagingDirectoryPrefix)
}

func cleanStage(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clean up bundle staging directory %s: %w", dir, err)
	}
	return nil
}
