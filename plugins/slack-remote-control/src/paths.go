package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func configPath() (string, error) {
	dir, err := xdgDir("XDG_CONFIG_HOME", ".config")
	return filepath.Join(dir, configFileName), err
}

// stateDir returns the state directory and creates it when it is missing.
func stateDir() (string, error) {
	dir, err := xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state"))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("creating the state directory: %w", err)
	}
	return dir, nil
}

// xdgDir returns the program's directory under the base directory variable
// names. The XDG specification says to ignore a value that is not absolute.
func xdgDir(variable, fallback string) (string, error) {
	base := os.Getenv(variable)
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("finding the home directory: %w", err)
		}
		base = filepath.Join(home, fallback)
	}
	return filepath.Join(base, programName), nil
}

// lockFile takes an exclusive flock on path, creating the file when it is
// missing. With wait unset its error wraps syscall.EWOULDBLOCK when another
// process holds the lock. Closing the file releases the lock.
func lockFile(path string, wait bool) (*os.File, error) {
	file, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(file.Fd()), how)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, syscall.EINTR) {
			_ = file.Close()
			return nil, fmt.Errorf("locking %s: %w", path, err)
		}
	}
}
