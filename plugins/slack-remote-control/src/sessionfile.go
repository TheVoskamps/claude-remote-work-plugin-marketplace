package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"gopkg.in/yaml.v3"
)

const (
	sessionSchemaVersion = 1

	// endedClean is the value of `ended` after a clean exit.
	endedClean = "clean"
)

// sessionState is what a resumed session needs, as session.yml holds it. Before
// the session has a thread, the file exists only to hold Relay.
type sessionState struct {
	SchemaVersion schemaVersion `yaml:"schema-version"`
	Workspace     string        `yaml:"workspace"`
	Channel       string        `yaml:"channel"`
	ThreadTS      string        `yaml:"thread-ts,omitempty"`
	Name          string        `yaml:"name,omitempty"` // the thread name as last posted
	LastReplyTS   string        `yaml:"last-reply-ts,omitempty"`
	Relay         string        `yaml:"relay,omitempty"`  // empty until set_relay sets it
	Paused        bool          `yaml:"paused,omitempty"` // a pause has not ended
	Ended         string        `yaml:"ended,omitempty"`
}

// schemaVersion refuses a number with a fraction, which yaml.v3 would cut off
// for an int.
type schemaVersion int

// UnmarshalYAML implements yaml.Unmarshaler.
func (v *schemaVersion) UnmarshalYAML(node *yaml.Node) error {
	if node.ShortTag() != "!!int" {
		return fmt.Errorf("`schema-version` is %q, which is not a whole number", node.Value)
	}
	return node.Decode((*int)(v))
}

// sessionIDPattern keeps a session ID from naming another directory.
var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func sessionPath(sessionID string) (string, error) {
	if !sessionIDPattern.MatchString(sessionID) {
		return "", fmt.Errorf("the session ID is %q, which names no directory", sessionID)
	}
	dir, err := stateDir()
	return filepath.Join(dir, sessionsDirName, sessionID, sessionFileName), err
}

// loadSessionState reads a session's state. Its error wraps fs.ErrNotExist when
// there is none, and errMalformedSession when the file does not hold one.
func loadSessionState(sessionID string) (sessionState, error) {
	path, err := sessionPath(sessionID)
	if err != nil {
		return sessionState{}, err
	}
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return sessionState{}, fmt.Errorf("reading the session's state: %w", err)
	}
	var state sessionState
	if err := yaml.Unmarshal(data, &state); err != nil {
		return sessionState{}, fmt.Errorf("%w: %w", errMalformedSession, err)
	}
	if state.SchemaVersion != sessionSchemaVersion || state.Workspace == "" || state.Channel == "" ||
		(state.ThreadTS == "") != (state.LastReplyTS == "") || state.ThreadTS == "" && state.Relay == "" ||
		state.Relay != "" && !isRelayLevel(state.Relay) {
		return sessionState{}, errMalformedSession
	}
	return state, nil
}

var errMalformedSession = errors.New("the session's state is malformed")

// startsAnew reports whether an error of loadSessionState means that the session
// needs a new thread.
func startsAnew(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, errMalformedSession)
}

func saveSessionState(sessionID string, state sessionState) error {
	path, err := sessionPath(sessionID)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err != nil {
		return fmt.Errorf("writing the session's state: %w", err)
	}
	state.SchemaVersion = sessionSchemaVersion
	data, err := yaml.Marshal(state)
	if err == nil {
		err = replaceFile(path, data, 0o600)
	}
	if err != nil {
		return fmt.Errorf("writing the session's state: %w", err)
	}
	return nil
}
