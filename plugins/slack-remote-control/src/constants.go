package main

import "time"

const (
	programName   = "slack-remote-control"
	hubSubcommand = "hub"

	configFileName = "config.yml"
	tokensFileName = "tokens"
	tokensLockName = "tokens.lock"
	socketFileName = "hub.sock"
	hubLockName    = "hub.lock"
	hubLogName     = "hub.log"

	manifestFileName = "slack-app-manifest.yaml"

	slackAPIEnv     = "SLACK_REMOTE_CONTROL_SLACK_API_URL"
	defaultSlackAPI = "https://slack.com/api/"

	// starterEnv tells a hub which client started it: that client sends the
	// same value in starterHeader.
	starterEnv    = "SLACK_REMOTE_CONTROL_STARTER"
	starterHeader = "Slack-Remote-Control-Starter"

	// protocolHeader carries the client's version. The hub refuses a request
	// whose version is not its own.
	protocolHeader = "Slack-Remote-Control-Protocol"

	opPost      = "post"
	opRestart   = "restart"
	opSubscribe = "subscribe"

	// hubReady is the line a hub writes to the client that started it once
	// its socket accepts requests.
	hubReady = "ready"

	defaultIdleTimeout = 5 * time.Minute
)

// These are variables so that tests can shorten them.
var (
	// version is set to the plugin's version by rebuild-binaries.sh.
	version = "0.0.0-dev"

	slackTimeout = 10 * time.Second

	// retryWait is the wait after the first temporary failure of a Slack call.
	// It doubles with every further one, up to maxRetryWait.
	retryWait    = time.Second
	maxRetryWait = time.Minute

	// A Socket Mode connection gets a ping every pingInterval, and counts as
	// dropped when one is not answered within pingTimeout.
	pingInterval = 30 * time.Second
	pingTimeout  = 10 * time.Second

	// hubWait caps how long a client looks for a hub. It is longer than
	// slackTimeout, which a restarting hub can spend on its last Slack call.
	hubWait = 15 * time.Second

	hubRetryPause = 100 * time.Millisecond

	formTimeout = time.Hour
)
