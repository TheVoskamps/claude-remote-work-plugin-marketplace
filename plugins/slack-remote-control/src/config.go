package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// route is the Slack channel a repository or an organization reports to.
type route struct {
	workspace string
	channel   string
}

type config struct {
	path        string
	idleTimeout time.Duration
	routes      map[string]route // keyed by the lower-case route key
}

var routeKeyPattern = regexp.MustCompile(`^(repo:[^/\s]+/[^/\s]+/[^/\s]+|org:[^/\s]+/[^/\s]+)$`)

// loadConfig reads config.yml. A missing file is a config with no routes.
func loadConfig() (*config, error) {
	path, err := configPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading the config: %w", err)
	}
	loaded, err := parseConfig(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	loaded.path = path
	return loaded, nil
}

func parseConfig(data []byte) (*config, error) {
	entries, err := yamlRoot(data)
	if err != nil {
		return nil, err
	}
	parsed := &config{idleTimeout: defaultIdleTimeout, routes: map[string]route{}}
	for _, entry := range entries {
		switch entry.key {
		case "idle-timeout":
			parsed.idleTimeout, err = parseIdleTimeout(entry.value)
		case "routes":
			err = parsed.addRoutes(entry.value)
		default:
			err = fmt.Errorf("unknown key `%s`", entry.key)
		}
		if err != nil {
			return nil, err
		}
	}
	return parsed, nil
}

func parseIdleTimeout(node *yaml.Node) (time.Duration, error) {
	text, err := yamlString(node)
	if err != nil {
		return 0, fmt.Errorf("`idle-timeout` %w; write a duration such as 5m", err)
	}
	timeout, err := time.ParseDuration(text)
	if err != nil || timeout < 0 {
		return 0, fmt.Errorf("`idle-timeout` is %q, which is not a duration such as 5m", text)
	}
	return timeout, nil
}

func (c *config) addRoutes(node *yaml.Node) error {
	entries, err := yamlEntries("`routes`", node)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !routeKeyPattern.MatchString(entry.key) {
			return fmt.Errorf("route key `%s` is neither repo:<host>/<owner>/<repo> nor org:<host>/<owner>", entry.key)
		}
		key := strings.ToLower(entry.key)
		if _, exists := c.routes[key]; exists {
			return fmt.Errorf("route `%s` is given twice; case does not count", entry.key)
		}
		if c.routes[key], err = parseRoute(entry); err != nil {
			return err
		}
	}
	return nil
}

func parseRoute(entry yamlEntry) (route, error) {
	var parsed route
	fields, err := yamlEntries(fmt.Sprintf("route `%s`", entry.key), entry.value)
	if err != nil {
		return parsed, err
	}
	for _, field := range fields {
		var target *string
		switch field.key {
		case "workspace":
			target = &parsed.workspace
		case "channel":
			target = &parsed.channel
		default:
			return parsed, fmt.Errorf("route `%s` has the unknown key `%s`", entry.key, field.key)
		}
		if *target, err = yamlString(field.value); err != nil {
			return parsed, fmt.Errorf("route `%s`: `%s` %w", entry.key, field.key, err)
		}
	}
	if parsed.workspace == "" {
		return parsed, fmt.Errorf("route `%s` has no `workspace`", entry.key)
	}
	if parsed.channel == "" {
		return parsed, fmt.Errorf("route `%s` has no `channel`", entry.key)
	}
	return parsed, nil
}

// routeFor returns the route of a repository: its own, or else its owner's.
func (c *config) routeFor(repo repository) (route, error) {
	keys := []string{
		fmt.Sprintf("repo:%s/%s/%s", repo.host, repo.owner, repo.name),
		fmt.Sprintf("org:%s/%s", repo.host, repo.owner),
	}
	for _, key := range keys {
		if found, exists := c.routes[strings.ToLower(key)]; exists {
			return found, nil
		}
	}
	return route{}, fmt.Errorf("%s has no route `%s` or `%s`", c.path, keys[0], keys[1])
}
