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
	"strings"

	"gopkg.in/yaml.v3"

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
	changed := len(kept) != len(entries)
	if changed {
		for _, document := range resolution.documents {
			restoreYAMLAnchors(document, make(map[string]*yaml.Node), false)
		}
	}
	return resolution.apply(bundleDir, version, changed)
}

// restoreYAMLAnchors moves a missing definition to its first remaining alias.
// Track the active definition by name to respect anchors that are redefined.
func restoreYAMLAnchors(node *yaml.Node, anchors map[string]*yaml.Node, clone bool) *yaml.Node {
	original := node
	if node.Kind == yaml.AliasNode {
		if anchors[node.Value] == node.Alias {
			return node
		}
		original = node.Alias
		definition := *original
		definition.HeadComment = node.HeadComment
		definition.LineComment = node.LineComment
		definition.FootComment = node.FootComment
		node, clone = &definition, true
	} else if clone {
		cloned := *node
		node = &cloned
	}
	if original.Anchor != "" {
		anchors[original.Anchor] = original
	}
	if clone {
		node.Content = slices.Clone(original.Content)
	}
	for i, child := range original.Content {
		node.Content[i] = restoreYAMLAnchors(child, anchors, clone)
	}
	return node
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
	original  resolutionFile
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

func readResolution(dir string) (resolutionDocument, error) {
	original, err := snapshotResolution(filepath.Join(dir, resolutionName))
	if err != nil {
		return resolutionDocument{}, fmt.Errorf("read resolution.yaml: %w", err)
	}
	raw := original.data
	if original.info == nil {
		raw = []byte("version: 1\n")
	}
	result, err := parseResolution(bytes.NewReader(raw))
	result.original = original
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

func (r resolutionDocument) apply(dir, removedLayer string, changed bool) (err error) {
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
	if changed {
		replacement, err = r.original.stage(filepath.Join(stage, resolutionName), raw)
		if err != nil {
			return err
		}
		if removedLayer != "" {
			if err := bundle.StageRemoval(stage, removedLayer, r.original.data, replacement.data); err != nil {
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
	keepStage, err = publishDirectoryEdit(dir, stage, removedLayer, r.original, replacement)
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
