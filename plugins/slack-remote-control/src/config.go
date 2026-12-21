package main

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// The keys of a route. A person writes the first two, and an approval the rest.
const (
	workspaceKey  = "workspace"
	channelKey    = "channel"
	approvedIDKey = "channel-approved-id"
	nameKey       = "channel-name"
	visibilityKey = "channel-visibility"
	approvedAtKey = "channel-approved"
)

// route is the Slack channel a repository or an organization reports to.
type route struct {
	key        string // as config.yml writes it
	workspace  string
	channel    string
	approvedID string // the channel that record is about
	record     channelRecord
}

// isApproved reports whether a person approved the route's channel. The record
// means nothing otherwise.
func (r route) isApproved() bool {
	return r.approvedID == r.channel && r.record.Name != "" && r.record.Visibility != "" && r.record.At != ""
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
	parsed := route{key: entry.key}
	fields, err := yamlEntries(fmt.Sprintf("route `%s`", entry.key), entry.value)
	if err != nil {
		return parsed, err
	}
	for _, field := range fields {
		var target *string
		switch field.key {
		case workspaceKey:
			target = &parsed.workspace
		case channelKey:
			target = &parsed.channel
		case approvedIDKey:
			target = &parsed.approvedID
		case nameKey:
			target = &parsed.record.Name
		case visibilityKey:
			target = &parsed.record.Visibility
		case approvedAtKey:
			target = &parsed.record.At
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
	if visibility := parsed.record.Visibility; visibility != "" && !visibilityPattern.MatchString(visibility) {
		return parsed, fmt.Errorf("route `%s`: `%s` is %q, which no channel has", entry.key, visibilityKey, visibility)
	}
	if at := parsed.record.At; at != "" {
		if _, err := parsed.record.oldestTS(); err != nil {
			return parsed, fmt.Errorf("route `%s`: `%s` is %q, which is not a time such as 2026-12-18T09:30:00Z", entry.key, approvedAtKey, at)
		}
	}
	return parsed, nil
}

// saveApproval writes the approval of a route's channel into config.yml as it
// is now. It fails when the route is no longer there or names another workspace
// or channel.
func saveApproval(approved route, record channelRecord) error {
	dir, err := stateDir()
	if err != nil {
		return err
	}
	lock, err := lockFile(filepath.Join(dir, configLockName), true)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()

	path, err := configPath()
	if err != nil {
		return err
	}
	// A rename onto a symbolic link would replace the link.
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("reading the config: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("reading the config: %w", err)
	}
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("reading the config: %w", err)
	}
	data, err = withApproval(data, approved, record)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := replaceFile(path, data, info.Mode().Perm()); err != nil {
		return fmt.Errorf("writing the config: %w", err)
	}
	return nil
}

// withApproval returns the config data with a route's approval set and every
// other key and comment as it was.
func withApproval(data []byte, approved route, record channelRecord) ([]byte, error) {
	before, err := parseConfig(data)
	if err != nil {
		return nil, err
	}
	key := strings.ToLower(approved.key)
	wanted, exists := before.routes[key]
	if !exists {
		return nil, fmt.Errorf("route `%s` is gone", approved.key)
	}
	if wanted.workspace != approved.workspace || wanted.channel != approved.channel {
		return nil, fmt.Errorf("route `%s` now names another workspace or channel", approved.key)
	}
	mapping, err := routeNode(data, key)
	if err != nil {
		return nil, err
	}
	edited, err := yamlSet(data, mapping, channelKey, []yamlField{
		{approvedIDKey, approved.channel}, {nameKey, record.Name}, {visibilityKey, record.Visibility}, {approvedAtKey, record.At},
	})
	if err != nil {
		return nil, fmt.Errorf("route `%s`: %w", approved.key, err)
	}
	wanted.approvedID, wanted.record = approved.channel, record
	before.routes[key] = wanted
	after, err := parseConfig(edited)
	if err != nil || after.idleTimeout != before.idleTimeout || !maps.Equal(after.routes, before.routes) {
		return nil, fmt.Errorf("route `%s` is written in a form that cannot be edited; "+
			"give it lines of its own for `workspace` and `channel`", approved.key)
	}
	return edited, nil
}

// routeNode returns the mapping of the route with the lower-case key.
func routeNode(data []byte, key string) (*yaml.Node, error) {
	entries, err := yamlRoot(data)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.key != "routes" {
			continue
		}
		routes, err := yamlEntries("`routes`", entry.value)
		if err != nil {
			return nil, err
		}
		for _, route := range routes {
			if strings.ToLower(route.key) == key {
				return route.value, nil
			}
		}
	}
	return nil, fmt.Errorf("route `%s` is gone", key)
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
