package main

import (
	"cmp"
	"strconv"
	"strings"
)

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
