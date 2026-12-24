package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"gopkg.in/yaml.v3"
)

const tokensSchemaVersion = 1

// tokenPair is what a workspace's Slack app is reached with.
type tokenPair struct {
	App string `yaml:"app-token"`
	Bot string `yaml:"bot-token"`
}

// loadTokens reads the tokens file in dir, refusing one that group or others
// can access. A missing file holds no pairs.
func loadTokens(dir string) (map[string]tokenPair, error) {
	path := filepath.Join(dir, tokensFileName)
	file, err := os.Open(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]tokenPair{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the tokens file: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("reading the tokens file: %w", err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return nil, fmt.Errorf("%s has mode %04o, open to group or others; its mode must be 0600", path, mode)
	}
	return readTokens(path, file)
}

func readTokens(path string, file io.Reader) (map[string]tokenPair, error) {
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("reading the tokens file: %w", err)
	}
	pairs, err := parseTokens(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return pairs, nil
}

func parseTokens(data []byte) (map[string]tokenPair, error) {
	entries, err := yamlRoot(data)
	if err != nil {
		// A YAML error can quote the file, and so a token.
		return nil, errors.New("the file is not valid YAML")
	}
	pairs := map[string]tokenPair{}
	schema := ""
	for _, entry := range entries {
		switch entry.key {
		case "schema-version":
			if schema, err = yamlString(entry.value); err != nil {
				err = fmt.Errorf("`schema-version` %w", err)
			}
		case "workspaces":
			pairs, err = parseWorkspaces(entry.value)
		default:
			err = fmt.Errorf("unknown key `%s`", entry.key)
		}
		if err != nil {
			return nil, err
		}
	}
	if schema == "" {
		return nil, errors.New("the file has no `schema-version`")
	}
	if schema != strconv.Itoa(tokensSchemaVersion) {
		return nil, fmt.Errorf("`schema-version` is %q, and this version reads only %d", schema, tokensSchemaVersion)
	}
	return pairs, nil
}

func parseWorkspaces(node *yaml.Node) (map[string]tokenPair, error) {
	workspaces, err := yamlEntries("`workspaces`", node)
	if err != nil {
		return nil, err
	}
	pairs := map[string]tokenPair{}
	for _, workspace := range workspaces {
		fields, err := yamlEntries(fmt.Sprintf("workspace `%s`", workspace.key), workspace.value)
		if err != nil {
			return nil, err
		}
		var pair tokenPair
		for _, field := range fields {
			var target *string
			switch field.key {
			case "app-token":
				target = &pair.App
			case "bot-token":
				target = &pair.Bot
			default:
				return nil, fmt.Errorf("workspace `%s` has the unknown key `%s`", workspace.key, field.key)
			}
			if *target, err = yamlString(field.value); err != nil {
				return nil, fmt.Errorf("workspace `%s`: `%s` %w", workspace.key, field.key, err)
			}
		}
		if pair.App == "" || pair.Bot == "" {
			return nil, fmt.Errorf("workspace `%s` lacks `app-token` or `bot-token`", workspace.key)
		}
		pairs[workspace.key] = pair
	}
	return pairs, nil
}

// storeTokens puts a workspace's pair into the tokens file in dir and keeps
// every other workspace's. It repairs the mode of a file open to others.
func storeTokens(dir, workspace string, pair tokenPair) error {
	lock, err := lockFile(filepath.Join(dir, tokensLockName), true)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()

	path := filepath.Join(dir, tokensFileName)
	pairs := map[string]tokenPair{}
	file, err := os.Open(filepath.Clean(path))
	if err == nil {
		pairs, err = readTokens(path, file)
		_ = file.Close()
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	pairs[workspace] = pair

	data, err := yaml.Marshal(struct {
		SchemaVersion int                  `yaml:"schema-version"`
		Workspaces    map[string]tokenPair `yaml:"workspaces"`
	}{tokensSchemaVersion, pairs})
	if err != nil {
		return fmt.Errorf("writing the tokens file: %w", err)
	}
	if err := replaceFile(path, data, 0o600); err != nil {
		return fmt.Errorf("writing the tokens file: %w", err)
	}
	return nil
}

// replaceFile swaps in a new file, so that no reader sees a partly written one.
// Its error names path and not the temporary file, whose name is another one on
// each call.
func replaceFile(path string, data []byte, mode os.FileMode) error {
	naming := func(err error) error {
		var onFile *fs.PathError
		var onRename *os.LinkError
		switch {
		case errors.As(err, &onFile):
			return &fs.PathError{Op: onFile.Op, Path: path, Err: onFile.Err}
		case errors.As(err, &onRename):
			return &fs.PathError{Op: onRename.Op, Path: path, Err: onRename.Err}
		}
		return err
	}
	// os.CreateTemp creates the file with mode 600.
	temporary, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return naming(err)
	}
	_, err = temporary.Write(data)
	if err == nil {
		err = temporary.Chmod(mode)
	}
	if err == nil {
		err = temporary.Sync()
	}
	err = errors.Join(naming(err), naming(temporary.Close()))
	if err == nil {
		err = naming(os.Rename(temporary.Name(), path))
	}
	if err != nil {
		return errors.Join(err, naming(os.Remove(temporary.Name())))
	}
	return nil
}
