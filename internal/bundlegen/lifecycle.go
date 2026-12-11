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

var errResolutionChanged = errors.New("resolution.yaml changed during the bundle edit; retry with the current file")

// Retire appends a transform override targeting the immediate newer layer.
func Retire(bundleDir, version string) error {
	root, unlock, err := openLockedDirectory(bundleDir)
	if err != nil {
		return err
	}
	defer unlock()

	layers, err := bundle.DirectoryLayers(root)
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

	pending, abandoned, err := bundle.DirectoryRemovalRecovery(root)
	if err != nil {
		return fmt.Errorf("inspect interrupted bundle removal: %w", err)
	}
	resolution, logical, err := readEditResolution(root, pending)
	if err != nil {
		return err
	}
	raw, err := bundle.ResolutionForRetirement(logical, version, next)
	if err != nil {
		return err
	}
	if err := bundle.ValidateDirectoryEdit(root, raw, ""); err != nil {
		return err
	}
	resolution, err = prepareDirectoryEdit(root, resolution, logical, raw, pending, abandoned)
	if err != nil {
		return err
	}
	return resolution.apply(root, "", raw)
}

// Remove deletes the oldest layer and its overrides, provided at least one
// layer remains and no remaining transform targets the removed version.
func Remove(bundleDir, version string) error {
	root, unlock, err := openLockedDirectory(bundleDir)
	if err != nil {
		return err
	}
	defer unlock()
	return removeFromDirectory(root, version)
}

func removeFromDirectory(root *os.Root, version string) error {
	pending, abandoned, err := bundle.DirectoryRemovalRecovery(root)
	if err != nil {
		return fmt.Errorf("inspect interrupted bundle removal: %w", err)
	}
	if pending != nil && pending.Version == version {
		return recoverDirectoryEdits(root, pending, abandoned)
	}

	layers, err := bundle.DirectoryLayers(root)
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

	resolution, logical, err := readEditResolution(root, pending)
	if err != nil {
		return err
	}
	raw, err := bundle.ResolutionWithoutVersion(logical, version)
	if err != nil {
		return err
	}
	if err := bundle.ValidateDirectoryEdit(root, raw, version); err != nil {
		return err
	}
	resolution, err = prepareDirectoryEdit(root, resolution, logical, raw, pending, abandoned)
	if err != nil {
		return err
	}
	return resolution.apply(root, version, raw)
}

func readEditResolution(root *os.Root, pending *bundle.PendingRemoval) (resolutionFile, []byte, error) {
	resolution, err := readResolution(root)
	if err != nil {
		return resolutionFile{}, nil, err
	}
	if pending == nil || pending.Published {
		return resolution, resolution.data, nil
	}
	if !pending.MatchesOriginalResolution(resolution.data) {
		return resolutionFile{}, nil, errResolutionChanged
	}
	return resolution, pending.Resolution, nil
}

func prepareDirectoryEdit(root *os.Root, resolution resolutionFile, logical, raw []byte, pending *bundle.PendingRemoval, abandoned []string) (resolutionFile, error) {
	if err := resolution.checkCurrent(root, resolutionName); err != nil {
		return resolutionFile{}, err
	}
	if raw != nil {
		if err := resolution.checkWritable(root); err != nil {
			return resolutionFile{}, err
		}
	}
	// Validation runs before recovery so a refused edit leaves the rollback copy.
	if err := recoverDirectoryEdits(root, pending, abandoned); err != nil {
		return resolutionFile{}, err
	}
	if pending != nil && !pending.Published {
		current, err := readResolution(root)
		if err != nil {
			return resolutionFile{}, err
		}
		if !bytes.Equal(current.data, logical) {
			return resolutionFile{}, errResolutionChanged
		}
		resolution = current
	}
	return resolution, nil
}

type resolutionFile struct {
	data []byte
	info fs.FileInfo
	acl  []byte
}

func snapshotResolution(root *os.Root, path string) (resolutionFile, error) {
	file, err := root.Open(path)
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
	if err != nil {
		return resolutionFile{}, err
	}
	acl, err := readResolutionACL(file)
	return resolutionFile{data: data, info: info, acl: acl}, err
}

func (r resolutionFile) checkCurrent(root *os.Root, path string) error {
	current, err := snapshotResolution(root, path)
	if err != nil {
		return fmt.Errorf("recheck resolution.yaml: %w", err)
	}
	if r.info == nil && current.info == nil {
		return nil
	}
	if r.info != nil && current.info != nil && os.SameFile(r.info, current.info) &&
		r.sameAccess(current) && r.info.ModTime().Equal(current.info.ModTime()) && bytes.Equal(r.data, current.data) {
		return nil
	}
	return errResolutionChanged
}

func (r resolutionFile) sameAccess(other resolutionFile) bool {
	return r.info.Mode() == other.info.Mode() && sameOwner(r.info, other.info) && bytes.Equal(r.acl, other.acl)
}

func readResolution(root *os.Root) (resolutionFile, error) {
	original, err := snapshotResolution(root, resolutionName)
	if err != nil {
		return resolutionFile{}, fmt.Errorf("read resolution.yaml: %w", err)
	}
	return original, nil
}

func (r resolutionFile) checkWritable(root *os.Root) error {
	if r.info == nil {
		return nil
	}
	file, err := root.OpenFile(resolutionName, os.O_WRONLY, 0)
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

func (r resolutionFile) apply(root *os.Root, removedLayer string, raw []byte) (err error) {
	stage, err := makeStagingDirectory(root, ".")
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
			err = errors.Join(err, finishRemoval(root, stage))
		} else {
			err = errors.Join(err, cleanStage(root, stage))
		}
	}()
	var replacement resolutionFile
	if raw != nil {
		replacement, err = r.stage(root, filepath.Join(stage, resolutionName), raw)
		if err != nil {
			return err
		}
	}
	if removedLayer != "" {
		// The staged manifest retains the permissions of the original.
		if err := root.Chmod(stage, 0o755); err != nil {
			return fmt.Errorf("make staged removal available to readers: %w", err)
		}
		if err := bundle.StageRemoval(root, stage, removedLayer, r.data, replacement.data); err != nil {
			return fmt.Errorf("record staged removal: %w", err)
		}
		recordedRemoval = true
	}
	keepStage, err = publishDirectoryEdit(root, stage, removedLayer, r, replacement)
	return err
}

// finishRemoval deletes the stage before its record, so the next edit can
// still find a stage that was not fully deleted.
func finishRemoval(root *os.Root, stage string) error {
	if err := root.RemoveAll(filepath.Join(stage, "layer")); err != nil {
		return fmt.Errorf("clean up removed layer in %s: %w", stage, err)
	}
	if err := cleanStage(root, stage); err != nil {
		return err
	}
	return bundle.ClearRemovalRecord(root, stage)
}

func (r resolutionFile) stage(root *os.Root, path string, raw []byte) (resolutionFile, error) {
	mode := fs.FileMode(0o644)
	if r.info != nil {
		mode = 0o600
	}
	file, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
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
		if err := preserveResolutionACL(file, r.acl); err != nil {
			return resolutionFile{}, fmt.Errorf("preserve resolution.yaml access ACL: %w", err)
		}
	}
	info, err := file.Stat()
	if err != nil {
		return resolutionFile{}, fmt.Errorf("stat staged resolution.yaml: %w", err)
	}
	if err := file.Close(); err != nil {
		return resolutionFile{}, fmt.Errorf("close staged resolution.yaml: %w", err)
	}
	return resolutionFile{data: raw, info: info, acl: r.acl}, nil
}

// publishDirectoryEdit keeps staging on disk if restoring the moved layer fails.
func publishDirectoryEdit(root *os.Root, stage, removedLayer string, original, replacement resolutionFile) (bool, error) {
	if err := original.checkCurrent(root, resolutionName); err != nil {
		return false, err
	}
	if replacement.info != nil {
		if err := original.checkWritable(root); err != nil {
			return false, err
		}
	}
	if removedLayer == "" {
		return false, original.publish(root, filepath.Join(stage, resolutionName))
	}
	stagedLayer := filepath.Join(stage, "layer")
	if err := root.Rename(removedLayer, stagedLayer); err != nil {
		return false, fmt.Errorf("move removed layer %q into staging: %w", removedLayer, err)
	}
	// The moved layer activates the staged manifest for directory readers.
	// Keep a concurrent operator save and restore the layer on failure.
	err := original.checkCurrent(root, resolutionName)
	if err == nil {
		if replacement.info == nil {
			return false, nil
		}
		err = original.publish(root, filepath.Join(stage, resolutionName))
		if err == nil {
			return false, nil
		}
	}
	if restoreErr := bundle.RestoreLayer(root, stagedLayer, removedLayer); restoreErr != nil {
		return true, errors.Join(err, fmt.Errorf("restore layer %q from %s: %w", removedLayer, filepath.Join(root.Name(), stage), restoreErr))
	}
	return false, err
}

func (r resolutionFile) publish(root *os.Root, staged string) error {
	var err error
	if r.info == nil {
		err = installNewResolution(root, staged)
		if errors.Is(err, fs.ErrExist) {
			return errResolutionChanged
		}
	} else {
		err = root.Rename(staged, resolutionName)
	}
	if err != nil {
		return fmt.Errorf("publish resolution.yaml: %w", err)
	}
	return nil
}

func openLockedDirectory(dir string) (*os.Root, func(), error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("open bundle directory: %w", err)
	}
	unlock, err := bundle.LockDirectoryForEdit(root)
	if err != nil {
		root.Close()
		return nil, nil, err
	}
	return root, func() {
		unlock()
		root.Close()
	}, nil
}

func recoverInterruptedEdits(root *os.Root) error {
	pending, abandoned, err := bundle.DirectoryRemovalRecovery(root)
	if err == nil {
		err = recoverDirectoryEdits(root, pending, abandoned)
	}
	return err
}

func recoverDirectoryEdits(root *os.Root, pending *bundle.PendingRemoval, abandoned []string) error {
	if err := recoverRemoval(root, pending, abandoned, stageOwnedByAnotherEditor); err != nil {
		return fmt.Errorf("recover interrupted bundle removal: %w", err)
	}
	if err := recoverReplacement(root); err != nil {
		return fmt.Errorf("recover interrupted bundle replacement: %w", err)
	}
	return nil
}

func recoverRemoval(root *os.Root, pending *bundle.PendingRemoval, abandoned []string, ownedByAnotherEditor func(*os.Root, string) bool) error {
	for _, name := range abandoned {
		if err := finishRemoval(root, name); err != nil {
			return err
		}
	}
	if pending == nil {
		return nil
	}
	stage := pending.Stage
	if err := bundle.ValidateDirectoryEdit(root, pending.Resolution, pending.Version); err != nil {
		return err
	}
	if !pending.Published {
		if err := publishRecoveredRemoval(root, stage, pending); err != nil {
			return err
		}
	}
	err := finishRemoval(root, stage)
	if errors.Is(err, fs.ErrPermission) && ownedByAnotherEditor(root, stage) {
		// The published bundle is complete. Its previous editor can clean up
		// the reserved backup if this editor cannot delete its contents.
		return bundle.ClearRemovalRecord(root, stage)
	}
	return err
}

func publishRecoveredRemoval(root *os.Root, stage string, pending *bundle.PendingRemoval) (err error) {
	original, err := snapshotResolution(root, resolutionName)
	if err != nil {
		return err
	}
	if original.info == nil || !pending.MatchesOriginalResolution(original.data) {
		return fmt.Errorf("resolution.yaml changed during bundle removal in %q; restore the staged layer before retrying", stage)
	}
	if err := original.checkWritable(root); err != nil {
		return err
	}
	staged := filepath.Join(stage, resolutionName)
	replacement, err := snapshotResolution(root, staged)
	if err != nil {
		return err
	}
	if replacement.info == nil || !bytes.Equal(replacement.data, pending.Resolution) {
		return fmt.Errorf("staged resolution.yaml changed during bundle removal in %q; restore the staged layer before retrying", stage)
	}
	if original.sameAccess(replacement) {
		if err := original.checkCurrentWritable(root); err != nil {
			return err
		}
		if err := original.publish(root, staged); !errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	// A shared editor can replace the live manifest using the bundle root.
	// Keep the interrupted editor's backup and staging intact until publication.
	tmp, err := makeStagingDirectory(root, ".")
	if err != nil {
		return fmt.Errorf("restage recovered resolution.yaml: %w", err)
	}
	defer func() { err = errors.Join(err, cleanStage(root, tmp)) }()
	updated := filepath.Join(tmp, resolutionName)
	if _, err := original.stage(root, updated, replacement.data); err != nil {
		return err
	}
	if err := original.checkCurrentWritable(root); err != nil {
		return err
	}
	if err := root.Rename(updated, staged); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return original.publish(root, updated)
		}
		return fmt.Errorf("refresh staged resolution.yaml: %w", err)
	}
	return original.publish(root, staged)
}

func (r resolutionFile) checkCurrentWritable(root *os.Root) error {
	if err := r.checkCurrent(root, resolutionName); err != nil {
		return err
	}
	return r.checkWritable(root)
}

func recoverReplacement(root *os.Root) error {
	pending, err := bundle.PendingDirectoryReplacement(root)
	if err != nil || pending == nil {
		return err
	}
	stage := pending.Stage
	backup := filepath.FromSlash(pending.Backup)
	if !pending.Published {
		if err := root.Rename(backup, pending.Version); err != nil {
			return err
		}
	}
	err = finishReplacement(root, stage, backup)
	if errors.Is(err, fs.ErrPermission) {
		// The live layer is complete. An editor who shares the bundle root
		// may leave reserved remnants they cannot delete.
		return bundle.ClearReplacementRecord(root, stage)
	}
	return err
}

func finishReplacement(root *os.Root, stage, backup string) error {
	if err := root.RemoveAll(backup); err != nil {
		return fmt.Errorf("clean up previous layer at %s: %w", backup, err)
	}
	if err := bundle.ClearReplacementRecord(root, stage); err != nil {
		return err
	}
	return cleanStage(root, stage)
}

func replaceLayer(root *os.Root, staged, live string, exchange func(*os.Root, string, string) error) (bool, error) {
	if err := exchange(root, staged, live); err == nil {
		return false, nil
	}
	stage := filepath.Dir(staged)
	if err := root.Chmod(stage, 0o755); err != nil {
		return false, fmt.Errorf("make staged replacement available to readers: %w", err)
	}
	if err := bundle.StageReplacement(root, stage, filepath.Base(live)); err != nil {
		return false, fmt.Errorf("record staged replacement: %w", err)
	}
	backup := bundle.ReplacementBackupPath(stage)
	if err := root.Rename(live, backup); err != nil {
		return false, fmt.Errorf("move existing layer %q into staging: %w", filepath.Base(live), err)
	}
	if err := root.Rename(staged, live); err != nil {
		err = fmt.Errorf("publish replacement layer %q: %w", filepath.Base(live), err)
		if restoreErr := bundle.RestoreLayer(root, backup, live); restoreErr != nil {
			return true, errors.Join(err, fmt.Errorf("restore layer from %s: %w", backup, restoreErr))
		}
		return false, err
	}
	return false, nil
}

func makeStagingDirectory(root *os.Root, parent string) (string, error) {
	stage := filepath.Join(parent, bundle.StagingDirectoryPrefix+rand.Text())
	return stage, root.Mkdir(stage, 0o700)
}

func cleanStage(root *os.Root, dir string) error {
	if err := root.RemoveAll(dir); err != nil {
		return fmt.Errorf("clean up bundle staging directory %s: %w", filepath.Join(root.Name(), dir), err)
	}
	return nil
}
