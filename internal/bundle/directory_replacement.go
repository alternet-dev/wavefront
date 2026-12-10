package bundle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

const replacementRecordSuffix = ".replace"

const PreviousLayerDirectory = "previous-layer"

// StageReplacement records the version name before its directory moves aside.
func StageReplacement(stage, version string) error {
	return writeEditRecord(stage+replacementRecordSuffix, []byte(version))
}

func ClearReplacementRecord(stage string) error {
	return removeRecord(stage + replacementRecordSuffix)
}

// PendingReplacement identifies a backup left by a forced replacement.
type PendingReplacement struct {
	Stage     string
	Version   string
	Published bool
}

func PendingDirectoryReplacement(dir string) (*PendingReplacement, error) {
	return pendingDirectoryReplacement(directorySource{os.DirFS(dir)})
}

func pendingDirectoryReplacement(source directorySource) (*PendingReplacement, error) {
	stages, err := stagingDirectories(source)
	if err != nil {
		return nil, err
	}
	var pending *PendingReplacement
	for _, stage := range stages {
		version, recordErr := readReplacementVersion(source, stage+replacementRecordSuffix)
		if errors.Is(recordErr, fs.ErrNotExist) || IsTemporaryEntry(version) {
			continue
		}
		// An incomplete stage needs no recovery, even if its record is unreadable.
		backup, err := fs.Lstat(source.FS, path.Join(stage, PreviousLayerDirectory))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if recordErr != nil {
			return nil, recordErr
		}
		if err != nil {
			return nil, err
		}
		if !backup.IsDir() {
			return nil, fmt.Errorf("invalid bundle replacement stage %q: expected a backup directory", stage)
		}
		if !validStagedVersion(version) {
			return nil, fmt.Errorf("invalid layer name in bundle replacement stage %q", stage)
		}
		live, err := fs.Lstat(source.FS, version)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err == nil && !live.IsDir() {
			return nil, fmt.Errorf("invalid live layer %q for bundle replacement stage %q", version, stage)
		}
		if pending != nil {
			return nil, errors.New("multiple interrupted bundle replacements")
		}
		pending = &PendingReplacement{Stage: stage, Version: version, Published: err == nil}
	}
	return pending, nil
}

func readReplacementVersion(source directorySource, record string) (string, error) {
	info, err := fs.Lstat(source.FS, record)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("invalid bundle replacement record %q: expected a regular file", record)
	}
	raw, err := source.readFile(record)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func validStagedVersion(version string) bool {
	return fs.ValidPath(version) && version != "." && !strings.ContainsAny(version, `/\`)
}
