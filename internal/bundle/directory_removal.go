package bundle

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const removalRecordSuffix = ".remove.json"

type removalRecord struct {
	Version         string `json:"version"`
	OriginalHash    string `json:"original_sha256"`
	ReplacementHash string `json:"replacement_sha256"`
	RecoveryHash    string `json:"recovery_sha256,omitempty"`
	Published       bool   `json:"published,omitempty"`
}

// StageRemoval binds the staged replacement to the live manifest in a record
// at the bundle root, where write access also permits replacing the live manifest.
// The record becomes active when the removed layer moves into staging.
func StageRemoval(root *os.Root, stage, version string, original, replacement []byte) error {
	record := removalRecord{Version: version, OriginalHash: resolutionHash(original)}
	if replacement != nil {
		record.ReplacementHash = resolutionHash(replacement)
	}
	return writeRemovalRecord(root, stage, record)
}

func writeRemovalRecord(root *os.Root, stage string, record removalRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return writeEditRecord(root, stage+removalRecordSuffix, raw)
}

func writeEditRecord(root *os.Root, name string, raw []byte) error {
	tmp := filepath.Join(filepath.Dir(name), TemporaryEntryPrefix+"record-"+rand.Text())
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	defer file.Close()
	if _, err := file.Write(raw); err != nil {
		return err
	}
	if err := file.Chmod(0o644); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

// ClearRemovalRecord removes the root record after publication or rollback.
func ClearRemovalRecord(root *os.Root, stage string) error {
	return removeRecord(root, stage+removalRecordSuffix)
}

func removeRecord(root *os.Root, name string) error {
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove bundle edit record %s: %w", name, err)
	}
	return nil
}

// PendingRemoval describes an interrupted removal. Resolution is populated
// while the staged manifest is needed for reads.
type PendingRemoval struct {
	Stage      string
	Version    string
	Resolution []byte
	Published  bool
	record     removalRecord
	abandoned  bool
}

// MatchesOriginalResolution checks that the live manifest still matches the
// one from which a pending removal was derived.
func (r PendingRemoval) MatchesOriginalResolution(raw []byte) bool {
	return resolutionHash(raw) == r.record.OriginalHash
}

// RecordRecoveryResolution records the validated bytes recovery will install
// if they differ from the original staged edit.
func (r *PendingRemoval) RecordRecoveryResolution(root *os.Root) error {
	hash := resolutionHash(r.Resolution)
	if hash == r.record.ReplacementHash || hash == r.record.RecoveryHash {
		return nil
	}
	record := r.record
	record.RecoveryHash = hash
	if err := writeRemovalRecord(root, r.Stage, record); err != nil {
		return err
	}
	r.record = record
	return nil
}

// RecordPublication confirms publication while the original stage remains.
func (r PendingRemoval) RecordPublication(root *os.Root) error {
	r.record.Published = true
	return writeRemovalRecord(root, r.Stage, r.record)
}

// DirectoryRemovalRecovery finds a pending removal and any abandoned stages,
// including deleted stages whose records remain. The caller must hold the
// directory edit lock through recovery.
func DirectoryRemovalRecovery(root *os.Root) (*PendingRemoval, []string, error) {
	source := directorySource{FS: root.FS()}
	pending, abandoned, err := scanDirectoryRemovals(source, true)
	if err != nil {
		return nil, nil, err
	}
	entries, err := source.readDir(".")
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		stage, isRecord := strings.CutSuffix(entry.Name(), removalRecordSuffix)
		if !isRecord || !strings.HasPrefix(stage, StagingDirectoryPrefix) {
			continue
		}
		if _, err := fs.Lstat(source.FS, stage); errors.Is(err, fs.ErrNotExist) {
			abandoned = append(abandoned, stage)
		} else if err != nil {
			return nil, nil, err
		}
	}
	return pending, abandoned, nil
}

func pendingDirectoryRemoval(source directorySource) (*PendingRemoval, error) {
	pending, _, err := scanDirectoryRemovals(source, false)
	return pending, err
}

func scanDirectoryRemovals(source directorySource, editing bool) (*PendingRemoval, []string, error) {
	stages, err := stagingDirectories(source)
	if err != nil {
		return nil, nil, err
	}
	var pending *PendingRemoval
	var abandoned []string
	for _, stage := range stages {
		removal, err := readPendingRemoval(source, stage, editing)
		if err != nil {
			return nil, nil, err
		}
		if removal == nil {
			continue
		}
		if removal.abandoned {
			abandoned = append(abandoned, stage)
			continue
		}
		if pending != nil {
			return nil, nil, errors.New("multiple interrupted bundle removals")
		}
		pending = removal
	}
	return pending, abandoned, nil
}

func readPendingRemoval(source directorySource, stage string, editing bool) (*PendingRemoval, error) {
	recordName := stage + removalRecordSuffix
	info, err := fs.Lstat(source.FS, recordName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("invalid bundle removal record %q: expected a regular file", recordName)
	}
	marker, err := source.readFile(recordName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record removalRecord
	if err := json.Unmarshal(marker, &record); err != nil {
		return nil, fmt.Errorf("read bundle removal stage %q: %w", stage, err)
	}
	version := record.Version
	if !validStagedVersion(version) {
		return nil, fmt.Errorf("invalid layer name in bundle removal stage %q", stage)
	}
	if IsTemporaryEntry(version) {
		return nil, nil
	}
	backupPath := path.Join(stage, "layer")
	if live, err := fs.Lstat(source.FS, version); !errors.Is(err, fs.ErrNotExist) {
		if err != nil || !editing || !live.IsDir() {
			return nil, err
		}
		// A restored layer makes the record inactive until the next move.
		// Clear it before another edit can reactivate it.
		_, err = fs.Lstat(source.FS, backupPath)
		if err == nil {
			return nil, fmt.Errorf("layer %q exists both live and in bundle removal stage %q; resolve the duplicate before retrying", version, stage)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return &PendingRemoval{Stage: stage, Version: version, abandoned: true}, nil
	}
	backup, err := fs.Lstat(source.FS, backupPath)
	if err == nil && !backup.IsDir() {
		return nil, fmt.Errorf("invalid bundle removal stage %q: expected a backup directory", stage)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	pending := &PendingRemoval{Stage: stage, Version: version, record: record}
	manifest := path.Join(stage, fileResolution)
	staged, err := fs.Lstat(source.FS, manifest)
	stageConsumed := errors.Is(err, fs.ErrNotExist)
	if err != nil && !stageConsumed {
		return nil, err
	}
	original, err := source.readFile(fileResolution)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// A direct removal consumes the staged manifest. Recovery publishes a
	// fresh file, then confirms publication in the record. If interrupted
	// between those steps, the recorded hash still identifies the edit.
	publicationConfirmed := stageConsumed || record.Published
	liveHash := resolutionHash(original)
	if publicationConfirmed || liveHash == record.ReplacementHash || liveHash == record.RecoveryHash {
		remaining, err := ResolutionWithoutVersion(original, version)
		if err == nil && remaining == nil {
			pending.Published = true
			return pending, nil
		}
		if publicationConfirmed {
			return nil, fmt.Errorf("resolution.yaml still references the removed layer in %q; restore the staged layer before retrying", stage)
		}
	}
	if liveHash != record.OriginalHash {
		return nil, fmt.Errorf("resolution.yaml changed during bundle removal in %q; restore the staged layer before retrying", stage)
	}
	if backup == nil || !staged.Mode().IsRegular() {
		return nil, fmt.Errorf("invalid bundle removal stage %q: expected a backup directory and a regular manifest", stage)
	}
	replacement, err := source.readFile(manifest)
	if err != nil {
		return nil, err
	}
	if resolutionHash(replacement) != record.ReplacementHash {
		return nil, fmt.Errorf("staged resolution.yaml changed during bundle removal in %q; restore the staged layer before retrying", stage)
	}
	expected, err := ResolutionWithoutVersion(original, version)
	if err != nil {
		return nil, fmt.Errorf("check bundle removal in %q: %w", stage, err)
	}
	if expected == nil || !bytes.Equal(replacement, expected) {
		// Earlier CLI revisions used only the alias's comments on a moved
		// anchor. Verify that exact edit and recover with the preserved comments.
		legacy, err := resolutionWithoutVersion(original, version, false)
		if err != nil || legacy == nil || !bytes.Equal(replacement, legacy) {
			return nil, fmt.Errorf("staged resolution.yaml in %q differs from the removal derived from the live manifest; restore the staged layer before retrying", stage)
		}
	}
	pending.Resolution = expected
	return pending, nil
}

func resolutionHash(raw []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
