package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// yamlEntry is one key of a YAML mapping with its value.
type yamlEntry struct {
	key     string
	value   *yaml.Node
	keyNode *yaml.Node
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
		entries = append(entries, yamlEntry{key.Value, node.Content[i+1], node.Content[i]})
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

// yamlField is a key with the string to set it to.
type yamlField struct{ key, value string }

// yamlQuoted matches a quoted scalar that ends on the line it starts on.
var yamlQuoted = regexp.MustCompile(`^(?:"(?:[^"\\\n]|\\.)*"|'(?:[^'\n]|'')*')`)

// yamlSet returns the document data with fields set in one of its mappings and
// every other byte as it was. It replaces the value of a key that is there, and
// adds the others at the key beside: after its line in a block mapping, and
// before it in a flow mapping. YAML has forms in which that gives another
// document than meant, so the caller must parse the result and check it.
func yamlSet(data []byte, mapping *yaml.Node, beside string, fields []yamlField) ([]byte, error) {
	entries, err := yamlEntries("the mapping", mapping)
	if err != nil {
		return nil, err
	}
	present := map[string]yamlEntry{}
	for _, entry := range entries {
		present[entry.key] = entry
	}
	at, err := yamlOffset(data, present[beside].keyNode)
	if err != nil {
		return nil, err
	}
	before, after := "", ", "
	if yamlTarget(mapping).Style&yaml.FlowStyle == 0 {
		if at, err = yamlOffset(data, present[beside].value); err != nil {
			return nil, err
		}
		if toEnd := bytes.IndexByte(data[at:], '\n'); toEnd >= 0 {
			at += toEnd
		} else {
			at = len(data)
		}
		newline := "\n"
		if at > 0 && at < len(data) && data[at-1] == '\r' {
			newline = "\r\n"
			at--
		}
		before, after = newline+strings.Repeat(" ", present[beside].keyNode.Column-1), ""
	}

	type edit struct {
		start, end int
		text       string
	}
	added := edit{start: at, end: at}
	var edits []edit
	for _, field := range fields {
		text := yamlScalar(field.value)
		old, exists := present[field.key]
		if !exists {
			added.text += before + field.key + ": " + text + after
			continue
		}
		start, err := yamlOffset(data, old.value)
		if err != nil {
			return nil, err
		}
		written := yamlQuoted.Find(data[start:])
		if written == nil && bytes.HasPrefix(data[start:], []byte(old.value.Value)) {
			written = []byte(old.value.Value)
		}
		if written == nil {
			return nil, fmt.Errorf("the value of `%s` is not on one line", field.key)
		}
		edits = append(edits, edit{start, start + len(written), text})
	}
	edits = append(edits, added)
	// From the end, so that no edit moves the place of a next one.
	slices.SortFunc(edits, func(a, b edit) int { return b.start - a.start })
	for _, edit := range edits {
		data = slices.Concat(data[:edit.start], []byte(edit.text), data[edit.end:])
	}
	return data, nil
}

// yamlOffset returns where in data a node starts.
func yamlOffset(data []byte, node *yaml.Node) (int, error) {
	if node == nil {
		return 0, errors.New("the key to write beside is missing")
	}
	offset := 0
	for range node.Line - 1 {
		length := bytes.IndexByte(data[offset:], '\n')
		if length < 0 {
			return 0, errors.New("the file has line breaks other than LF and CRLF")
		}
		offset += length + 1
	}
	for range node.Column - 1 {
		_, size := utf8.DecodeRune(data[offset:])
		offset += size
	}
	return offset, nil
}

var yamlPlain = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} _:-]*$`)

// yamlScalar writes a string on one line, quoted unless every YAML reader takes
// the plain text for that string or for a time.
func yamlScalar(text string) string {
	var document yaml.Node
	if yamlPlain.MatchString(text) && yaml.Unmarshal([]byte(text), &document) == nil {
		node := document.Content[0]
		if tag := node.ShortTag(); node.Kind == yaml.ScalarNode && node.Value == text && (tag == "!!str" || tag == "!!timestamp") {
			return text
		}
	}
	quoted, _ := json.Marshal(text) // A string always encodes, and to valid YAML.
	return string(quoted)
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
