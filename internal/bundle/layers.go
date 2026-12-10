package bundle

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
)

// TemporaryEntryPrefix is reserved for staging files and backing up layers.
const TemporaryEntryPrefix = ".wavefront-tmp-"

// StagingDirectoryPrefix identifies private work directories made by the CLI.
const StagingDirectoryPrefix = TemporaryEntryPrefix + "stage-"

const StageMarkerSuffix = ".stage"

// IsTemporaryEntry identifies a staging entry at the bundle root. A directory
// with its own manifest is a layer even if it predates the reserved prefix.
// lstat checks paths relative to the bundle root.
func IsTemporaryEntry(entry fs.DirEntry, lstat func(string) error) (bool, error) {
	name := entry.Name()
	if !strings.HasPrefix(name, TemporaryEntryPrefix) {
		return false, nil
	}
	if !entry.IsDir() {
		return true, nil
	}
	err := lstat(path.Join(name, fileVersions))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if errors.Is(err, fs.ErrPermission) && strings.HasPrefix(name, StagingDirectoryPrefix) {
		// A name alone cannot distinguish a private stage from an
		// existing layer that the reader cannot traverse.
		if lstat(name+StageMarkerSuffix) == nil {
			return true, nil
		}
	}
	return false, err
}

// DirectoryLayers lists a directory bundle's layer names in version order.
func DirectoryLayers(dir string) ([]string, error) {
	names, err := layerDirs(directorySource{os.DirFS(dir)}, dir)
	if err != nil {
		return nil, err
	}
	if err := sortVersions(names); err != nil {
		return nil, err
	}
	return names, nil
}

// layerDirs keeps the source's lexical directory order for loading.
func layerDirs(source bundleSource, label string) ([]string, error) {
	entries, err := source.readDir(".")
	if err != nil {
		return nil, &ReadError{File: label, Err: err}
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		temporary, err := IsTemporaryEntry(entry, source.lstat)
		if err != nil {
			return nil, &ReadError{File: path.Join(label, entry.Name()), Err: err}
		}
		if !temporary {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		return nil, &ValidationError{Reason: "bundle directory contains no layers"}
	}
	return names, nil
}

// stagingDirectories ignores legacy layers using the staging prefix.
func stagingDirectories(source directorySource) ([]string, error) {
	entries, err := source.readDir(".")
	if err != nil {
		return nil, err
	}
	var stages []string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), StagingDirectoryPrefix) {
			continue
		}
		temporary, err := IsTemporaryEntry(entry, source.lstat)
		if err != nil {
			return nil, err
		}
		if temporary {
			stages = append(stages, entry.Name())
		}
	}
	return stages, nil
}
