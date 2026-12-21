// Command slack-remote-control connects a repository to a Slack channel. One
// binary holds the hub, which talks to Slack, and the commands that reach it.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// commandFailure is a failure with an exit status of its own.
type commandFailure struct {
	status  int
	message string
}

func (f *commandFailure) Error() string { return f.message }

// argumentUsage is what a command takes after its name.
var argumentUsage = map[string]string{
	"app-link": " <name>",
	"post":     " [--repo=<host>/<owner>/<repo>] <text>",
	"test":     " [--repo=<host>/<owner>/<repo>]",
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes one command line and returns its exit status. A failure is one
// line on stderr.
func run(args []string, stdout, stderr io.Writer) int {
	err := dispatch(args, stdout)
	if err == nil {
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "%s: %s\n", programName, oneLine(err.Error()))
	var failure *commandFailure
	if errors.As(err, &failure) {
		return failure.status
	}
	return 1
}

func dispatch(args []string, stdout io.Writer) error {
	const names = "app-link, hub, post, session, test or tokens"
	if len(args) == 0 {
		return errors.New("name a command: " + names)
	}
	switch name, rest := args[0], args[1:]; name {
	case "app-link":
		return runAppLink(rest, stdout)
	case hubSubcommand:
		return runHub(rest, stdout)
	case "post":
		return runPost(rest, stdout)
	case sessionSubcommand:
		return runSession(rest, os.Stdin, stdout)
	case "test":
		return runTest(rest, stdout)
	case "tokens":
		return runTokens(rest, stdout)
	default:
		return fmt.Errorf("unknown command %q: use %s", name, names)
	}
}

// parseArgs parses a command's arguments with flags and requires exactly
// `want` positional ones, which it returns.
func parseArgs(flags *flag.FlagSet, args []string, want int) ([]string, error) {
	flags.SetOutput(io.Discard)
	usage := programName + " " + flags.Name() + argumentUsage[flags.Name()]
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, errors.New("usage: " + usage)
		}
		return nil, fmt.Errorf("%w; usage: %s", err, usage)
	}
	if flags.NArg() != want {
		return nil, fmt.Errorf("expected %d argument(s), got %d; usage: %s", want, flags.NArg(), usage)
	}
	return flags.Args(), nil
}

func newFlagSet(name string) *flag.FlagSet {
	return flag.NewFlagSet(name, flag.ContinueOnError)
}

func oneLine(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }), " ")
}
