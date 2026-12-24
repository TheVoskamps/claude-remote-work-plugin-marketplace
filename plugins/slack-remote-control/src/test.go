package main

import (
	"context"
	"fmt"
	"io"
)

const testText = programName + " test: reply to this message in its thread."

// runTest is the `test` command. It posts a message and prints the first reply
// a person makes to it.
func runTest(args []string, stdout io.Writer) error {
	flags := newRouteFlagSet("test")
	if _, err := parseArgs(flags, args, 0); err != nil {
		return err
	}
	to, err := findRoute(flags)
	if err != nil {
		return err
	}
	dir, err := stateDir()
	if err != nil {
		return err
	}
	client := newHubClient(dir)
	posted, err := client.message(context.Background(), about(to, opPost, "", testText))
	if err != nil {
		return fmt.Errorf("posting the test message: %w", err)
	}
	to.channel = posted.Channel
	reply, err := client.firstReply(to, posted.TS)
	if err != nil {
		return fmt.Errorf("waiting for a reply: %w", err)
	}
	_, err = fmt.Fprintln(stdout, reply)
	return err
}
