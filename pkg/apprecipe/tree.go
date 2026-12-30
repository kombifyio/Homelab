package apprecipe

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

// MaxComposeBytes bounds a Compose text a caller hands in.
const MaxComposeBytes = 64 << 10

// Bounds of a parsed Compose text after its aliases are expanded. The largest
// template of the catalog stays far below them.
const (
	maxTreeNodes = 20000
	maxTreeDepth = 32
	maxTreeBytes = 1 << 20
)

// ComposeError is a Compose text that is not read at all.
type ComposeError struct{ Message string }

func (e *ComposeError) Error() string { return e.Message }

func composeErrorf(format string, args ...any) error {
	return &ComposeError{Message: fmt.Sprintf(format, args...)}
}

// ParseCompose reads one Compose text into plain maps, lists and scalars.
// Scalars keep their written text (a missing value is nil), so "0644" and
// "yes" stay what the author wrote. Aliases and merge keys are expanded within
// fixed bounds, so a small text cannot grow into a large one. Custom tags,
// repeated keys and more than one YAML document are refused.
func ParseCompose(raw []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 || len(raw) > MaxComposeBytes {
		return nil, composeErrorf("the Compose text must have 1..%d bytes", MaxComposeBytes)
	}
	if bytes.Contains(raw, []byte(markerPrefix)) {
		return nil, composeErrorf("the Compose text uses a reserved placeholder")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var document, second yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return nil, composeErrorf("the Compose text is not valid YAML")
	}
	if err := decoder.Decode(&second); !errors.Is(err, io.EOF) {
		return nil, composeErrorf("the Compose text must be one YAML document")
	}
	budget := &treeBudget{nodes: maxTreeNodes, bytes: maxTreeBytes}
	tree, err := budget.convert(&document, 0)
	if err != nil {
		return nil, err
	}
	root, ok := tree.(map[string]any)
	if !ok {
		return nil, composeErrorf("the Compose text must be a mapping with services")
	}
	return root, nil
}

type treeBudget struct{ nodes, bytes int }

func (b *treeBudget) spend(node *yaml.Node, depth int) error {
	b.nodes--
	b.bytes -= len(node.Value)
	if depth > maxTreeDepth || b.nodes < 0 || b.bytes < 0 {
		return composeErrorf("the Compose text is too deep or too large once its aliases are expanded")
	}
	return nil
}

func (b *treeBudget) convert(node *yaml.Node, depth int) (any, error) {
	if err := b.spend(node, depth); err != nil {
		return nil, err
	}
	switch node.Kind {
	case yaml.DocumentNode:
		if len(node.Content) != 1 {
			return nil, composeErrorf("the Compose text is empty")
		}
		return b.convert(node.Content[0], depth+1)
	case yaml.AliasNode:
		if node.Alias == nil {
			return nil, composeErrorf("the Compose text names an unknown alias")
		}
		return b.convert(node.Alias, depth+1)
	case yaml.ScalarNode:
		switch node.ShortTag() {
		case "!!null":
			return nil, nil
		case "!!str", "!!int", "!!float", "!!bool", "!!timestamp":
			return node.Value, nil
		}
		return nil, composeErrorf("the Compose text uses the unsupported tag %s", node.ShortTag())
	case yaml.SequenceNode:
		if tag := node.ShortTag(); tag != "!!seq" {
			return nil, composeErrorf("the Compose text uses the unsupported tag %s", tag)
		}
		list := make([]any, 0, len(node.Content))
		for _, item := range node.Content {
			value, err := b.convert(item, depth+1)
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		return list, nil
	case yaml.MappingNode:
		return b.convertMapping(node, depth)
	}
	return nil, composeErrorf("the Compose text holds an unknown YAML node")
}

func (b *treeBudget) convertMapping(node *yaml.Node, depth int) (any, error) {
	if tag := node.ShortTag(); tag != "!!map" {
		return nil, composeErrorf("the Compose text uses the unsupported tag %s", tag)
	}
	result := make(map[string]any, len(node.Content)/2)
	var merged []map[string]any
	for index := 0; index+1 < len(node.Content); index += 2 {
		key := node.Content[index]
		value, err := b.convert(node.Content[index+1], depth+1)
		if err != nil {
			return nil, err
		}
		if key.Kind != yaml.ScalarNode {
			return nil, composeErrorf("the Compose text uses a key that is no plain text")
		}
		if key.ShortTag() == "!!merge" {
			sources, err := mergeSources(value)
			if err != nil {
				return nil, err
			}
			merged = append(merged, sources...)
			continue
		}
		if _, repeated := result[key.Value]; repeated {
			return nil, composeErrorf("the Compose text repeats a key")
		}
		result[key.Value] = value
	}
	for _, source := range merged {
		for key, value := range source {
			if _, set := result[key]; !set {
				result[key] = value
			}
		}
	}
	return result, nil
}

func mergeSources(value any) ([]map[string]any, error) {
	switch typed := value.(type) {
	case map[string]any:
		return []map[string]any{typed}, nil
	case []any:
		sources := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			source, ok := item.(map[string]any)
			if !ok {
				return nil, composeErrorf("the Compose text merges something that is no mapping")
			}
			sources = append(sources, source)
		}
		return sources, nil
	}
	return nil, composeErrorf("the Compose text merges something that is no mapping")
}
