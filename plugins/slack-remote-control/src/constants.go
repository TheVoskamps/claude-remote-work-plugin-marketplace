package main

import "time"

const (
	programName       = "slack-remote-control"
	hubSubcommand     = "hub"
	sessionSubcommand = "session"

	configFileName = "config.yml"
	configLockName = "config.lock"
	tokensFileName = "tokens"
	tokensLockName = "tokens.lock"
	socketFileName = "hub.sock"
	hubLockName    = "hub.lock"
	hubLogName     = "hub.log"

	// minHubVersionFileName is the file that holds the lowest version of which a
	// hub may run.
	minHubVersionFileName = "min-hub-version"

	// A session's state is in sessionsDirName/<session ID>/sessionFileName.
	sessionsDirName = "sessions"
	sessionFileName = "session.yml"

	manifestFileName = "slack-app-manifest.yaml"

	slackAPIEnv     = "SLACK_REMOTE_CONTROL_SLACK_API_URL"
	defaultSlackAPI = "https://slack.com/api/"

	// starterEnv tells a hub which client started it: that client sends the
	// same value in starterHeader.
	starterEnv    = "SLACK_REMOTE_CONTROL_STARTER"
	starterHeader = "Slack-Remote-Control-Starter"

	// protocolHeader carries the client's version. The hub gives way to a client
	// of a higher version, and refuses one too far below its own.
	protocolHeader = "Slack-Remote-Control-Protocol"

	// projectDirEnv names the directory a session started in. Claude Code sets
	// it for the session's MCP servers.
	projectDirEnv = "CLAUDE_PROJECT_DIR"

	// enabledEnv says with enabledValue that a session is to run in Slack.
	enabledEnv   = "SLACK_REMOTE_CONTROL"
	enabledValue = "1"

	// titlePlaceholder is what hooks.json gives as the session's title. One that
	// arrives as it stands there was not filled in, and is no title.
	titlePlaceholder = "${session_title}"

	// The names by which Claude Code knows the session server and the plugin.
	channelSource = "plugin:slack-remote-control:slack"
	pluginID      = "slack-remote-control@thevoskamps-remote-work"

	opChannel   = "channel"
	opEnd       = "end"
	opPost      = "post"
	opRestart   = "restart"
	opSubscribe = "subscribe"
	opUpdate    = "update"

	// The names of a stream's events.
	eventMessage        = "message"
	eventInteractive    = "interactive"
	eventChannelChanged = codeChannelChanged
	eventLost           = "slack-connection-lost"
	eventReestablished  = "slack-connection-reestablished"

	// The names of the buttons under a permission request.
	allowAction = "allow"
	denyAction  = "deny"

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

	// finalWait is how long the hub waits, after a subscriber disconnected, for
	// another one to the same thread before it posts the subscriber's `final`.
	finalWait = 10 * time.Second

	// returnWait is how long the hub keeps the clicks for a thread whose stream it
	// ended itself. It is longer than maxRetryWait, which a client can wait before it
	// subscribes again.
	returnWait = 2 * time.Minute

	// deliveryWait is how long a delivered reply has to start a turn.
	deliveryWait = 10 * time.Second

	formTimeout = time.Hour
)
