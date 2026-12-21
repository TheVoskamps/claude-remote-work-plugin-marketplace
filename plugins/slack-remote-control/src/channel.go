package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The words of a channel's visibility, which are separated by a space.
const (
	private        = "private"
	public         = "public"
	externalShared = "external-shared"
	orgShared      = "org-shared"
)

const askForDialog = "ask Claude to open the approval dialog"

// channelRecord is a channel's name and visibility at one time: as a person
// approved them, or as Slack gives them. At is an RFC 3339 time.
type channelRecord struct {
	Name       string `json:"name"`
	Visibility string `json:"visibility"`
	At         string `json:"at"`
}

var visibilityPattern = regexp.MustCompile(`^(` + private + `|` + public + `)( ` + externalShared + `)?( ` + orgShared + `)?$`)

func visibilityOf(isPrivate, isExternalShared, isOrgShared bool) string {
	visibility := public
	if isPrivate {
		visibility = private
	}
	if isExternalShared {
		visibility += " " + externalShared
	}
	if isOrgShared {
		visibility += " " + orgShared
	}
	return visibility
}

func recordTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// oldestTS returns the message time that stands for the record's At. It returns
// an error when At is not a time.
func (r channelRecord) oldestTS() (string, error) {
	at, err := time.Parse(time.RFC3339, r.At)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d.%06d", at.Unix(), at.Nanosecond()/1000), nil
}

// olderThan reports whether the record was made before other. A time that is
// none counts as the oldest.
func (r channelRecord) olderThan(other channelRecord) bool {
	mine, _ := time.Parse(time.RFC3339, r.At)
	others, _ := time.Parse(time.RFC3339, other.At)
	return mine.Before(others)
}

// matches reports whether two records describe the same channel state. Their
// times do not count.
func (r channelRecord) matches(other channelRecord) bool {
	return r.Name == other.Name && r.Visibility == other.Visibility
}

// changedError is the failure for a channel whose state differs from the
// approved record.
func (r channelRecord) changedError(channel string, current channelRecord) *wireError {
	var differences []string
	if r.Name != current.Name {
		differences = append(differences, fmt.Sprintf("its name was `%s` and is now `%s`", r.Name, current.Name))
	}
	if r.Visibility != current.Visibility {
		differences = append(differences, fmt.Sprintf("its visibility was `%s` and is now `%s`", r.Visibility, current.Visibility))
	}
	return &wireError{codeChannelChanged, fmt.Sprintf("channel %s changed since it was approved: %s; %s",
		channel, strings.Join(differences, ", and "), askForDialog)}
}

// pausedNotice is the message that tells the people in a thread why it went
// quiet.
func (r channelRecord) pausedNotice(current channelRecord) string {
	was, is := strings.Fields(r.Visibility), strings.Fields(current.Visibility)
	gained := func(word string) bool { return !slices.Contains(was, word) && slices.Contains(is, word) }
	lost := func(word string) bool { return slices.Contains(was, word) && !slices.Contains(is, word) }
	var changes []string
	for _, change := range []struct {
		happened bool
		words    string
	}{
		{r.Name != current.Name, fmt.Sprintf("renamed from `%s` to `%s`", r.Name, current.Name)},
		{gained(public), "made public"},
		{gained(private), "made private"},
		{gained(externalShared), "shared with another organization"},
		{gained(orgShared), "shared within the organization"},
		{lost(externalShared), "unshared from other organizations"},
		{lost(orgShared), "unshared within the organization"},
	} {
		if change.happened {
			changes = append(changes, change.words)
		}
	}
	return fmt.Sprintf("Paused: this channel was %s. Waiting for a yes or no at the session's terminal.", strings.Join(changes, " and "))
}

// approvalQuestion asks a person to approve a route's channel as it is now.
func approvalQuestion(to route, current channelRecord) string {
	is := spokenVisibility(current.Visibility)
	if !to.isApproved() {
		return fmt.Sprintf("Use the Slack channel `%s`, which is %s, for %s?", current.Name, is, to.key)
	}
	was := spokenVisibility(to.record.Visibility)
	var change string
	switch {
	case to.record.Visibility == current.Visibility:
		change = fmt.Sprintf("`%s` is now `%s`, still %s.", to.record.Name, current.Name, is)
	case to.record.Name == current.Name:
		change = fmt.Sprintf("`%s` was %s and is now %s.", current.Name, was, is)
	default:
		change = fmt.Sprintf("`%s` is now `%s`. It was %s and is now %s.", to.record.Name, current.Name, was, is)
	}
	return fmt.Sprintf("%s Keep using it for %s?", change, to.key)
}

func spokenVisibility(visibility string) string {
	return strings.NewReplacer(
		" "+externalShared, ", shared with another organization",
		" "+orgShared, ", shared within the organization",
	).Replace(visibility)
}
