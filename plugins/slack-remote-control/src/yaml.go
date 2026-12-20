package main

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

// yamlEntry is one key of a YAML mapping with its value.
type yamlEntry struct {
	key   string
	value *yaml.Node
}

// yamlRoot parses a document and returns its top-level entries.
func yamlRoot(data []byte) ([]yamlEntry, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	if len(document.Content) == 0 {
		return nil, nil
	}
	return yamlEntries("the file", document.Content[0])
}

// yamlEntries returns the entries of a mapping in file order, none for an empty
// value. Its errors name keys and never quote a value, which may be a token.
func yamlEntries(name string, node *yaml.Node) ([]yamlEntry, error) {
	node = yamlTarget(node)
	if yamlEmpty(node) {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s is not a mapping", name)
	}
	var entries []yamlEntry
	seen := map[string]bool{}
	for i := 0; i < len(node.Content); i += 2 {
		key := yamlTarget(node.Content[i])
		if key.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("%s has a key that is not a string", name)
		}
		if seen[key.Value] {
			return nil, fmt.Errorf("key `%s` is given twice", key.Value)
		}
		seen[key.Value] = true
		entries = append(entries, yamlEntry{key.Value, node.Content[i+1]})
	}
	return entries, nil
}

// yamlString returns a scalar's text, and an error when it is empty or not a
// scalar.
func yamlString(node *yaml.Node) (string, error) {
	node = yamlTarget(node)
	if node.Kind != yaml.ScalarNode {
		return "", errors.New("is not a string")
	}
	if yamlEmpty(node) || node.Value == "" {
		return "", errors.New("is empty")
	}
	return node.Value, nil
}

func yamlEmpty(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.Tag == "!!null"
}

func yamlTarget(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}
