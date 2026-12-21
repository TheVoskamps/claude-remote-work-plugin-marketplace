package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// maxAppName is the most characters Slack allows in an app's name.
const maxAppName = 35

// runAppLink is the `app-link` command.
func runAppLink(args []string, stdout io.Writer) error {
	positional, err := parseArgs(newFlagSet("app-link"), args, 1)
	if err != nil {
		return err
	}
	path, err := manifestPath()
	if err != nil {
		return err
	}
	manifest, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("reading the Slack app manifest: %w", err)
	}
	link, err := appLink(manifest, positional[0])
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, link)
	return err
}

// manifestPath finds the manifest the plugin ships beside bin/. The program is
// in the plugin at bin/<os>-<cpu>/slack-remote-control.
func manifestPath() (string, error) {
	executable, err := os.Executable()
	if err == nil {
		executable, err = filepath.EvalSymlinks(executable)
	}
	if err != nil {
		return "", fmt.Errorf("finding this program: %w", err)
	}
	return filepath.Join(filepath.Dir(executable), "..", "..", manifestFileName), nil
}

// appLink returns the link that creates an app from the manifest under name.
func appLink(manifest []byte, name string) (string, error) {
	if name == "" {
		return "", errors.New("the app's name is empty")
	}
	if length := utf8.RuneCountInString(name); length > maxAppName {
		return "", fmt.Errorf("the app's name has %d characters, and Slack allows %d", length, maxAppName)
	}
	named, err := nameManifest(manifest, name)
	if err != nil {
		return "", fmt.Errorf("naming the app in the Slack app manifest: %w", err)
	}
	escaped := strings.ReplaceAll(url.QueryEscape(string(named)), "+", "%20")
	return "https://api.slack.com/apps?new_app=1&manifest_yaml=" + escaped, nil
}

// nameManifest returns the manifest with name as the app's and its bot's name.
func nameManifest(manifest []byte, name string) ([]byte, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(manifest, &document); err != nil {
		return nil, err
	}
	for _, path := range [][]string{{"display_information", "name"}, {"features", "bot_user", "display_name"}} {
		node, err := yamlAt(&document, path)
		if err != nil {
			return nil, err
		}
		node.SetString(name)
	}
	return yaml.Marshal(&document)
}

// yamlAt returns the value that a path of keys leads to in a document.
func yamlAt(document *yaml.Node, path []string) (*yaml.Node, error) {
	if len(document.Content) == 0 {
		return nil, errors.New("the file is empty")
	}
	node, name := document.Content[0], "the file"
	for _, key := range path {
		entries, err := yamlEntries(name, node)
		if err != nil {
			return nil, err
		}
		at := slices.IndexFunc(entries, func(entry yamlEntry) bool { return entry.key == key })
		if at < 0 {
			return nil, fmt.Errorf("%s has no key `%s`", name, key)
		}
		node, name = entries[at].value, "`"+key+"`"
	}
	return node, nil
}
