package bundle

import (
	"os"
	"strings"
)

// TemporaryEntryPrefix is reserved for bundle edits.
const TemporaryEntryPrefix = ".wavefront-tmp-"

// StagingDirectoryPrefix identifies work directories made by the CLI.
const StagingDirectoryPrefix = TemporaryEntryPrefix + "stage-"

// IsTemporaryEntry reports whether a bundle root name uses the reserved prefix.
// Check case variants so they cannot alias edit state on case-insensitive disks.
func IsTemporaryEntry(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), TemporaryEntryPrefix)
}

// DirectoryLayers lists the layer names discovered in a directory bundle.
func DirectoryLayers(dir string) ([]string, error) {
	return layerDirs(directorySource{os.DirFS(dir)}, dir)
}

// layerDirs keeps the source's lexical directory order for loading.
func layerDirs(source bundleSource, label string) ([]string, error) {
	entries, err := source.readDir(".")
	if err != nil {
		return nil, &ReadError{File: label, Err: err}
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && !IsTemporaryEntry(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		return nil, &ValidationError{Reason: "bundle directory contains no layers"}
	}
	return names, nil
}

func stagingDirectories(source directorySource) ([]string, error) {
	entries, err := source.readDir(".")
	if err != nil {
		return nil, err
	}
	var stages []string
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), StagingDirectoryPrefix) {
			stages = append(stages, entry.Name())
		}
	}
	return stages, nil
}
