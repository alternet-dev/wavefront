package bundle

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// ResolutionForRetirement appends the override for a previously unretired version.
func ResolutionForRetirement(raw []byte, version, target string) ([]byte, error) {
	resolution, err := parseResolution(raw)
	if err != nil {
		return nil, err
	}
	for _, entry := range resolution.overrides.Content {
		ref, err := readOverrideReference(entry)
		if err != nil {
			return nil, err
		}
		if ref.ContractVersion == version {
			return nil, fmt.Errorf("version %q already has an override in resolution.yaml; retire only scaffolds a fresh override", version)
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
	}{version, shim{Target: target}}); err != nil {
		return nil, fmt.Errorf("encode retirement override: %w", err)
	}
	resolution.overrides.Content = append(resolution.overrides.Content, &entry)
	return resolution.encode()
}

// ResolutionWithoutVersion removes the version's overrides and refuses
// incoming transform references. A nil result means no edit is needed.
func ResolutionWithoutVersion(raw []byte, version string) ([]byte, error) {
	return resolutionWithoutVersion(raw, version, true)
}

func resolutionWithoutVersion(raw []byte, version string, preserveAnchorComments bool) ([]byte, error) {
	resolution, err := parseResolution(raw)
	if err != nil {
		return nil, err
	}
	entries := resolution.overrides.Content
	kept := make([]*yaml.Node, 0, len(entries))
	for i, entry := range entries {
		ref, err := readOverrideReference(entry)
		if err != nil {
			return nil, err
		}
		if ref.ContractVersion == version {
			continue
		}
		if ref.Transform != nil && strings.TrimSpace(ref.Transform.Target) == version {
			return nil, fmt.Errorf("refusing to remove %q: resolution.yaml overrides[%d] for version %q names it in transform.target", version, i, ref.ContractVersion)
		}
		kept = append(kept, entry)
	}
	if len(kept) == len(entries) {
		return nil, nil
	}
	resolution.overrides.Content = kept
	for _, document := range resolution.documents {
		restoreYAMLAnchors(document, make(map[string]*yaml.Node), false, preserveAnchorComments)
	}
	return resolution.encode()
}

// restoreYAMLAnchors moves a missing definition to its first remaining alias.
// Track the active definition by name to respect anchors that are redefined.
func restoreYAMLAnchors(node *yaml.Node, anchors map[string]*yaml.Node, clone, preserveAnchorComments bool) *yaml.Node {
	original := node
	if node.Kind == yaml.AliasNode {
		if anchors[node.Value] == node.Alias {
			return node
		}
		original = node.Alias
		definition := *original
		if preserveAnchorComments {
			definition.HeadComment = joinYAMLComments(definition.HeadComment, node.HeadComment)
			if node.LineComment != "" {
				definition.HeadComment = joinYAMLComments(definition.HeadComment, definition.LineComment)
				definition.LineComment = node.LineComment
			}
			definition.FootComment = joinYAMLComments(definition.FootComment, node.FootComment)
		} else {
			definition.HeadComment = node.HeadComment
			definition.LineComment = node.LineComment
			definition.FootComment = node.FootComment
		}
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
		node.Content[i] = restoreYAMLAnchors(child, anchors, clone, preserveAnchorComments)
	}
	return node
}

func joinYAMLComments(first, second string) string {
	if first == "" {
		return second
	}
	if second == "" {
		return first
	}
	return first + "\n" + second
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
}

func parseResolution(raw []byte) (resolutionDocument, error) {
	if raw == nil {
		raw = []byte("version: 1\n")
	}
	var result resolutionDocument
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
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
	result.overrides = resolutionYAMLField(root, "overrides", make(map[*yaml.Node]bool))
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

// resolutionYAMLField follows YAML merge keys in the same order as the decoder, so a
// sequence inherited through a merge can be edited at its original node.
func resolutionYAMLField(node *yaml.Node, key string, visited map[*yaml.Node]bool) *yaml.Node {
	if visited[node] {
		return nil
	}
	visited[node] = true
	switch node.Kind {
	case yaml.AliasNode:
		return resolutionYAMLField(node.Alias, key, visited)
	case yaml.SequenceNode:
		for _, child := range node.Content {
			if field := resolutionYAMLField(child, key, visited); field != nil {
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
			return resolutionYAMLField(merge, key, visited)
		}
	}
	return nil
}

func (r resolutionDocument) encode() ([]byte, error) {
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	for _, document := range r.documents {
		if err := encoder.Encode(document); err != nil {
			return nil, fmt.Errorf("encode resolution.yaml: %w", err)
		}
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("finish resolution.yaml: %w", err)
	}
	return out.Bytes(), nil
}
