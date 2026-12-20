package main

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// runAppLink is the `app-link` command.
func runAppLink(args []string, stdout io.Writer) error {
	if _, err := parseArgs(newFlagSet("app-link"), args, 0); err != nil {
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
	_, err = fmt.Fprintln(stdout, appLink(string(manifest)))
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

func appLink(manifest string) string {
	escaped := strings.ReplaceAll(url.QueryEscape(manifest), "+", "%20")
	return "https://api.slack.com/apps?new_app=1&manifest_yaml=" + escaped
}
