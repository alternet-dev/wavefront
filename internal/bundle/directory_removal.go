package bundle

import (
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

const removalRecordName = "remove.json"

type removalRecord struct {
	Version        string `json:"version"`
	ResolutionHash string `json:"resolution_sha256"`
}

// StageRemoval records the manifest a staged replacement was validated against.
// The record becomes active when the removed layer moves into the staging directory.
func StageRemoval(stage, version string, original []byte) error {
	record := removalRecord{Version: version, ResolutionHash: resolutionHash(original)}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	name := filepath.Join(stage, removalRecordName)
	if err := os.WriteFile(name, raw, 0o644); err != nil {
		return err
	}
	return os.Chmod(name, 0o644)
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
	stagedResolution := path.Join(stage, fileResolution)
	for _, name := range []string{"layer", fileResolution, removalRecordName} {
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
	marker, err := source.readFile(path.Join(stage, removalRecordName))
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
	if resolutionHash(original) != record.ResolutionHash {
		return nil, fmt.Errorf("resolution.yaml changed during bundle removal in %q; restore the staged layer before retrying", stage)
	}
	return &PendingRemoval{Stage: stage, Version: version, Resolution: replacement}, nil
}

func resolutionHash(raw []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
