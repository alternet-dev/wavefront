package bundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

const removalRecordSuffix = ".remove.json"

type removalRecord struct {
	Version         string `json:"version"`
	OriginalHash    string `json:"original_sha256"`
	ReplacementHash string `json:"replacement_sha256"`
}

// StageRemoval binds the staged replacement to the live manifest in a record
// at the bundle root, where write access also permits replacing the live manifest.
// The record becomes active when the removed layer moves into staging.
func StageRemoval(stage, version string, original, replacement []byte) (err error) {
	record := removalRecord{version, resolutionHash(original), resolutionHash(replacement)}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(stage+removalRecordSuffix, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, file.Close())
		if err != nil {
			err = errors.Join(err, ClearRemovalRecord(stage))
		}
	}()
	if _, err := file.Write(raw); err != nil {
		return err
	}
	return file.Chmod(0o644)
}

// ClearRemovalRecord removes the root record after publication or rollback.
func ClearRemovalRecord(stage string) error {
	name := stage + removalRecordSuffix
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove bundle removal record: %w", err)
	}
	return nil
}

// PendingRemoval describes a layer already moved aside whose replacement
// resolution.yaml has yet to be installed at the bundle root.
type PendingRemoval struct {
	Stage      string
	Version    string
	Resolution []byte
}

// PendingDirectoryRemoval returns the validated view of an interrupted removal.
func PendingDirectoryRemoval(dir string) (*PendingRemoval, error) {
	return pendingDirectoryRemoval(directorySource{os.DirFS(dir)})
}

func pendingDirectoryRemoval(source directorySource) (*PendingRemoval, error) {
	entries, err := source.readDir(".")
	if err != nil {
		return nil, err
	}
	var pending *PendingRemoval
	for _, entry := range entries {
		stage := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(stage, StagingDirectoryPrefix) {
			continue
		}
		temporary, err := IsTemporaryEntry(entry, func(manifest string) error {
			return source.lstat(path.Join(stage, manifest))
		})
		if err != nil {
			return nil, err
		}
		if !temporary {
			continue
		}
		removal, err := readPendingRemoval(source, stage)
		if err != nil {
			return nil, err
		}
		if removal != nil {
			if pending != nil {
				return nil, errors.New("multiple interrupted bundle removals")
			}
			pending = removal
		}
	}
	return pending, nil
}

func readPendingRemoval(source directorySource, stage string) (*PendingRemoval, error) {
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
	stagedResolution := path.Join(stage, fileResolution)
	for _, name := range []string{"layer", fileResolution} {
		info, err := fs.Lstat(source.FS, path.Join(stage, name))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if (name == "layer" && !info.IsDir()) || (name != "layer" && !info.Mode().IsRegular()) {
			return nil, fmt.Errorf("invalid bundle removal stage %q: unexpected entry %q", stage, name)
		}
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
	if !fs.ValidPath(version) || version == "." || strings.ContainsAny(version, `/\`) {
		return nil, fmt.Errorf("invalid layer name in bundle removal stage %q", stage)
	}
	if err := source.lstat(version); !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	original, err := source.readFile(fileResolution)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	replacement, err := source.readFile(stagedResolution)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // Publication consumed the staged manifest.
	}
	if err != nil {
		return nil, err
	}
	if resolutionHash(original) != record.OriginalHash {
		return nil, fmt.Errorf("resolution.yaml changed during bundle removal in %q; restore the staged layer before retrying", stage)
	}
	if resolutionHash(replacement) != record.ReplacementHash {
		return nil, fmt.Errorf("staged resolution.yaml changed during bundle removal in %q; restore the staged layer before retrying", stage)
	}
	expected, err := ResolutionWithoutVersion(original, version)
	if err != nil {
		return nil, fmt.Errorf("check bundle removal in %q: %w", stage, err)
	}
	if expected == nil || !bytes.Equal(replacement, expected) {
		return nil, fmt.Errorf("staged resolution.yaml in %q differs from the removal derived from the live manifest; restore the staged layer before retrying", stage)
	}
	return &PendingRemoval{Stage: stage, Version: version, Resolution: expected}, nil
}

func resolutionHash(raw []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
