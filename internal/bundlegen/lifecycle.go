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
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/alternet-dev/wavefront/internal/bundle"
)

const resolutionName = "resolution.yaml"

// Retire appends a transform override targeting the immediate newer layer.
func Retire(bundleDir, version string) error {
	layers, err := sortedLayers(bundleDir)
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
	for _, entry := range resolution.overrides.Content {
		ref, err := readOverrideReference(entry)
		if err != nil {
			return err
		}
		if ref.ContractVersion == version {
			return fmt.Errorf("version %q already has an override in resolution.yaml; retire only scaffolds a fresh override", version)
		}
	}
	type shim struct {
		Target   string      `yaml:"target"`
		Request  []yaml.Node `yaml:"request"`
		Response []yaml.Node `yaml:"response"`
	}
	var entry yaml.Node
	if err := entry.Encode(struct {
		ContractVersion string `yaml:"contract_version"`
		Transform       shim   `yaml:"transform"`
	}{version, shim{Target: layers[index+1]}}); err != nil {
		return fmt.Errorf("encode retirement override: %w", err)
	}
	resolution.overrides.Content = append(resolution.overrides.Content, &entry)
	return resolution.apply(bundleDir, "", true)
}

// Remove deletes the oldest layer and its overrides, provided at least one
// layer remains and no remaining transform targets the removed version.
func Remove(bundleDir, version string) error {
	layers, err := sortedLayers(bundleDir)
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
	entries := resolution.overrides.Content
	kept := make([]*yaml.Node, 0, len(entries))
	for i, entry := range entries {
		ref, err := readOverrideReference(entry)
		if err != nil {
			return err
		}
		if ref.ContractVersion == version {
			continue
		}
		if ref.Transform != nil && strings.TrimSpace(ref.Transform.Target) == version {
			return fmt.Errorf("refusing to remove %q: resolution.yaml overrides[%d] for version %q names it in transform.target", version, i, ref.ContractVersion)
		}
		kept = append(kept, entry)
	}
	resolution.overrides.Content = kept
	return resolution.apply(bundleDir, version, len(kept) != len(entries))
}

func sortedLayers(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read bundle dir: %w", err)
	}
	var layers []string
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), bundle.TemporaryEntryPrefix) {
			layers = append(layers, entry.Name())
		}
	}
	bundle.SortVersions(layers)
	return layers, nil
}

type overrideReference struct {
	ContractVersion string `yaml:"contract_version"`
	Transform       *struct {
		Target string `yaml:"target"`
	} `yaml:"transform"`
}

func readOverrideReference(node *yaml.Node) (overrideReference, error) {
	var ref overrideReference
	if err := node.Decode(&ref); err != nil {
		return ref, fmt.Errorf("parse resolution override at line %d: %w", node.Line, err)
	}
	ref.ContractVersion = strings.TrimSpace(ref.ContractVersion)
	return ref, nil
}

type resolutionDocument struct {
	documents []*yaml.Node
	overrides *yaml.Node
	fileMode  *fs.FileMode
}

func readResolution(dir string) (resolutionDocument, error) {
	var result resolutionDocument
	file, err := os.Open(filepath.Join(dir, resolutionName))
	if errors.Is(err, fs.ErrNotExist) {
		return parseResolution(strings.NewReader("version: 1\n"))
	}
	if err != nil {
		return result, fmt.Errorf("read resolution.yaml: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return result, fmt.Errorf("stat resolution.yaml: %w", err)
	}
	result, err = parseResolution(file)
	mode := info.Mode().Perm()
	result.fileMode = &mode
	return result, err
}

func parseResolution(reader io.Reader) (resolutionDocument, error) {
	var result resolutionDocument
	decoder := yaml.NewDecoder(reader)
	for {
		var document yaml.Node
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return result, fmt.Errorf("parse resolution.yaml: %w", err)
		}
		result.documents = append(result.documents, &document)
	}
	if len(result.documents) == 0 || result.documents[0].Content[0].Kind != yaml.MappingNode {
		return result, fmt.Errorf("parse resolution.yaml: expected a mapping")
	}
	root := result.documents[0].Content[0]
	result.overrides = yamlField(root, "overrides", make(map[*yaml.Node]bool))
	if result.overrides == nil {
		result.overrides = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "overrides"}, result.overrides)
	} else {
		if result.overrides.Kind == yaml.AliasNode {
			result.overrides = result.overrides.Alias
		}
		if result.overrides.ShortTag() == "!!null" {
			result.overrides.Kind, result.overrides.Tag, result.overrides.Value = yaml.SequenceNode, "!!seq", ""
		}
		if result.overrides.Kind != yaml.SequenceNode {
			return result, fmt.Errorf("parse resolution.yaml: expected overrides to be a sequence")
		}
	}
	return result, nil
}

// yamlField follows YAML merge keys in the same order as the decoder, so a
// sequence inherited through a merge can be edited at its original node.
func yamlField(node *yaml.Node, key string, visited map[*yaml.Node]bool) *yaml.Node {
	if visited[node] {
		return nil
	}
	visited[node] = true
	switch node.Kind {
	case yaml.AliasNode:
		return yamlField(node.Alias, key, visited)
	case yaml.SequenceNode:
		for _, child := range node.Content {
			if field := yamlField(child, key, visited); field != nil {
				return field
			}
		}
	case yaml.MappingNode:
		var merge *yaml.Node
		for i := 0; i < len(node.Content); i += 2 {
			name, value := node.Content[i], node.Content[i+1]
			if name.ShortTag() == "!!merge" {
				merge = value
			} else if name.Value == key {
				return value
			}
		}
		if merge != nil {
			return yamlField(merge, key, visited)
		}
	}
	return nil
}

func (r resolutionDocument) apply(dir, removedLayer string, changed bool) error {
	var raw []byte
	if changed {
		var out bytes.Buffer
		encoder := yaml.NewEncoder(&out)
		encoder.SetIndent(2)
		for _, document := range r.documents {
			if err := encoder.Encode(document); err != nil {
				return fmt.Errorf("encode resolution.yaml: %w", err)
			}
		}
		if err := encoder.Close(); err != nil {
			return fmt.Errorf("finish resolution.yaml: %w", err)
		}
		raw = out.Bytes()
	}
	if err := bundle.ValidateDirectoryEdit(dir, raw, removedLayer); err != nil {
		return err
	}

	var stagedFile string
	if changed {
		stage, err := os.MkdirTemp(dir, bundle.TemporaryEntryPrefix)
		if err != nil {
			return fmt.Errorf("stage resolution.yaml: %w", err)
		}
		defer os.RemoveAll(stage)
		stagedFile = filepath.Join(stage, resolutionName)
		mode := fs.FileMode(0o644)
		if r.fileMode != nil {
			mode = *r.fileMode
		}
		if err := os.WriteFile(stagedFile, raw, mode); err != nil {
			return fmt.Errorf("write staged resolution.yaml: %w", err)
		}
		if r.fileMode != nil {
			if err := os.Chmod(stagedFile, mode); err != nil {
				return fmt.Errorf("preserve resolution.yaml permissions: %w", err)
			}
		}
	}

	publish := func() error {
		if stagedFile != "" {
			if err := os.Rename(stagedFile, filepath.Join(dir, resolutionName)); err != nil {
				return fmt.Errorf("publish resolution.yaml: %w", err)
			}
		}
		return nil
	}
	if removedLayer != "" {
		return withLayerBackup(filepath.Join(dir, removedLayer), publish)
	}
	return publish()
}

// withLayerBackup makes the old layer recoverable until the new state is
// published. Leave the backup available if restoration itself fails.
func withLayerBackup(layer string, publish func() error) error {
	dir, err := os.MkdirTemp(filepath.Dir(layer), bundle.TemporaryEntryPrefix)
	if err != nil {
		return fmt.Errorf("stage layer backup: %w", err)
	}
	backup := filepath.Join(dir, filepath.Base(layer))
	if err := os.Rename(layer, backup); err != nil {
		_ = os.RemoveAll(dir)
		return fmt.Errorf("back up layer: %w", err)
	}
	if err := publish(); err != nil {
		if restoreErr := os.Rename(backup, layer); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore layer from %s: %w", backup, restoreErr))
		}
		_ = os.RemoveAll(dir)
		return err
	}
	_ = os.RemoveAll(dir)
	return nil
}
