package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
)

const repoFlag = "repo"

// repository names a repository as a route key does.
type repository struct {
	host  string
	owner string
	name  string
}

var (
	repoArgumentPattern = regexp.MustCompile(`^([^/\s]+)/([^/\s]+)/([^/\s]+)$`)

	remotePatterns = []*regexp.Regexp{
		regexp.MustCompile(`^git@([^/:@\s]+):([^/\s]+)/([^/\s]+?)(?:\.git)?$`),
		regexp.MustCompile(`^ssh://git@([^/:@\s]+)/([^/\s]+)/([^/\s]+?)(?:\.git)?$`),
		regexp.MustCompile(`^https://([^/:@\s]+)/([^/\s]+)/([^/\s]+?)(?:\.git)?$`),
	}
)

// runPost is the `post` command.
func runPost(args []string, stdout io.Writer) error {
	flags := newRouteFlagSet("post")
	positional, err := parseArgs(flags, args, 1)
	if err != nil {
		return err
	}
	text := positional[0]
	if text == "" {
		return errors.New("the text to post is empty")
	}
	to, err := findRoute(flags)
	if err != nil {
		return err
	}
	dir, err := stateDir()
	if err != nil {
		return err
	}
	posted, err := newHubClient(dir).message(context.Background(), about(to, opPost, "", text))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "posted %s %s\n", posted.Channel, posted.TS)
	return err
}

// newRouteFlagSet returns the flags of a command that finds its route with
// findRoute.
func newRouteFlagSet(name string) *flag.FlagSet {
	flags := newFlagSet(name)
	flags.String(repoFlag, "", "")
	return flags
}

// findRoute returns the approved route of the repository that --repo names, or
// without it of the current checkout's.
func findRoute(flags *flag.FlagSet) (route, error) {
	var repo repository
	var err error
	repoGiven := false
	flags.Visit(func(*flag.Flag) { repoGiven = true })
	if repoGiven {
		repo, err = parseRepoArgument(flags.Lookup(repoFlag).Value.String())
	} else {
		repo, err = originRepository("")
	}
	if err != nil {
		return route{}, err
	}
	loaded, err := loadConfig()
	if err != nil {
		return route{}, err
	}
	found, err := loaded.routeFor(repo)
	if err == nil && !found.isApproved() {
		err = fmt.Errorf("the channel of route `%s` is not approved; %s", found.key, askForDialog)
	}
	return found, err
}

func parseRepoArgument(argument string) (repository, error) {
	match := repoArgumentPattern.FindStringSubmatch(argument)
	if match == nil {
		return repository{}, fmt.Errorf("`repo` is %q, not <host>/<owner>/<repo>", argument)
	}
	return repository{match[1], match[2], match[3]}, nil
}

// originRepository returns the repository that the `origin` remote of the
// checkout at dir names. An empty dir is the working directory.
func originRepository(dir string) (repository, error) {
	if _, err := outputIn(dir, exec.Command("git", "rev-parse", "--git-dir")); err != nil {
		return repository{}, fmt.Errorf("finding the repository without `repo` needs a git checkout: %w", err)
	}
	remote, err := outputIn(dir, exec.Command("git", "remote", "get-url", "origin"))
	if err != nil {
		return repository{}, fmt.Errorf("the checkout has no usable `origin` remote: %w", err)
	}
	return parseRemote(remote)
}

// parseRemote reads a remote URL. Its error leaves the URL out, which may carry
// a credential.
func parseRemote(remote string) (repository, error) {
	for _, pattern := range remotePatterns {
		if match := pattern.FindStringSubmatch(remote); match != nil {
			return repository{match[1], match[2], match[3]}, nil
		}
	}
	return repository{}, errors.New("the `origin` remote has none of the forms git@<host>:<owner>/<repo>, " +
		"ssh://git@<host>/<owner>/<repo> and https://<host>/<owner>/<repo>")
}

// outputIn runs a command in dir, or in the working directory when dir is empty,
// and returns its output. When the command exits non-zero, the error is its
// stderr.
func outputIn(dir string, command *exec.Cmd) (string, error) {
	command.Dir = dir
	output, err := command.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return "", errors.New(strings.TrimSpace(string(exit.Stderr)))
	}
	return strings.TrimSpace(string(output)), err
}
