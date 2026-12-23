package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// olderClients says which clients of a lower version a hub serves. Those of
// another major version it never does.
type olderClients struct {
	sameMajor bool   // every one with the hub's major version
	minors    uint64 // without sameMajor, how far below the hub's a minor version may be
}

var defaultOlderClients = olderClients{minors: 2}

// serves reports whether a hub of version hub serves a client, whose version is
// lower.
func (o olderClients) serves(hub, client string) bool {
	hubMajor, hubMinor := majorMinor(hub)
	major, minor := majorMinor(client)
	return major == hubMajor && (o.sameMajor || hubMinor-minor <= o.minors)
}

// oldest returns the lowest major and minor version that a hub of version hub
// serves, with the patch version 0.
func (o olderClients) oldest(hub string) string {
	major, minor := majorMinor(hub)
	if o.sameMajor {
		return fmt.Sprintf("%d.0.0", major)
	}
	return fmt.Sprintf("%d.%d.0", major, minor-min(minor, o.minors))
}

// refusal is what a client is told that the hub does not serve.
func (o olderClients) refusal(hub, client string) string {
	return fmt.Sprintf("This session runs %[1]s %[2]s, and the hub runs %[3]s. Remote work over Slack is suspended for this session "+
		"until it runs %[1]s %[4]s or later.", programName, client, hub, o.oldest(hub))
}

func majorMinor(text string) (major, minor uint64) {
	core, _ := splitVersion(text)
	parts := strings.SplitN(core, ".", 3)
	major, _ = strconv.ParseUint(parts[0], 10, 64)
	if len(parts) > 1 {
		minor, _ = strconv.ParseUint(parts[1], 10, 64)
	}
	return major, minor
}

// readMinHubVersion returns the lowest version of which a hub may run, and an
// empty text when dir has no such record.
func readMinHubVersion(dir string) (string, error) {
	path := filepath.Join(dir, minHubVersionFileName)
	data, err := os.ReadFile(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the lowest hub version: %w", err)
	}
	lowest := strings.TrimSpace(string(data))
	if !versionPattern.MatchString(lowest) {
		return "", fmt.Errorf("%s holds %q, which is not a version", path, lowest)
	}
	return lowest, nil
}

// raiseMinHubVersion records that no hub of a lower version than lowest may run.
// Only the holder of the hub lock may call it.
func raiseMinHubVersion(dir, lowest string) error {
	if current, err := readMinHubVersion(dir); err == nil && current != "" && compareVersions(current, lowest) >= 0 {
		return nil
	}
	return replaceFile(filepath.Join(dir, minHubVersionFileName), []byte(lowest+"\n"), 0o600)
}

// compareVersions orders two semantic versions by precedence: negative when a
// is lower than b, positive when it is higher. Build metadata does not count.
func compareVersions(a, b string) int {
	coreA, preA := splitVersion(a)
	coreB, preB := splitVersion(b)
	if order := compareIdentifiers(coreA, coreB); order != 0 {
		return order
	}
	switch {
	case preA == preB:
		return 0
	case preA == "":
		return 1
	case preB == "":
		return -1
	}
	return compareIdentifiers(preA, preB)
}

func splitVersion(text string) (core, prerelease string) {
	text, _, _ = strings.Cut(text, "+")
	core, prerelease, _ = strings.Cut(text, "-")
	return core, prerelease
}

// compareIdentifiers compares dot-separated identifiers from the left. Numbers
// compare as numbers and are lower than words; with all else equal, the shorter
// list is lower.
func compareIdentifiers(a, b string) int {
	partsA, partsB := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(partsA), len(partsB)) {
		numberA, errA := strconv.ParseUint(partsA[i], 10, 64)
		numberB, errB := strconv.ParseUint(partsB[i], 10, 64)
		order := 0
		switch {
		case errA == nil && errB == nil:
			order = cmp.Compare(numberA, numberB)
		case errA == nil:
			order = -1
		case errB == nil:
			order = 1
		default:
			order = strings.Compare(partsA[i], partsB[i])
		}
		if order != 0 {
			return order
		}
	}
	return cmp.Compare(len(partsA), len(partsB))
}
