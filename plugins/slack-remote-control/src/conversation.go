package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// What a session's thread shows beside its turns.
const (
	endedText       = "Session ended."
	contactLostText = "Contact with this session lost."
	resumedText     = "Session resumed."
	contactBackText = "Contact with this session reestablished."
	approvedText    = "Channel approved again. Turns and replies from the pause were dropped."
	heldText        = "Held until the current turn ends."
	undeliveredText = "Reply not delivered: this session is not accepting Slack input. Launch it with " +
		"--dangerously-load-development-channels plugin:" + pluginID + ", or use the cr wrapper from cc-tools in " +
		"TheVoskamps/claude-plugins-marketplace."
)

// What the person at the terminal reads beside failures.
const (
	slackLostLine = "Contact with Slack lost."
	slackBackLine = "Contact with Slack reestablished."
	notNowLine    = "Slack stays stopped for this session. To change that, ask Claude to open the approval dialog."
	stoppedEnding = "Slack is stopped for this session; " + askForDialog
)

// errPaused means that the session is paused and posts nothing. startPause sees to
// what the person is told of a pause, so this error is never given to note.
var errPaused = errors.New("slack is stopped for this session until its channel is approved; " + askForDialog)

// The kinds of failure. The person reads a failure once for as long as its kind
// keeps the same cause.
const (
	configFailure = "config"
	postFailure   = "post"
	updateFailure = "update"
	streamFailure = "stream"
	eventFailure  = "event"
	stateFailure  = "state"
)

// conversation holds a session's conversation in its Slack thread. Only the
// server's jobs may use it.
type conversation struct {
	server *sessionServer
	ctx    context.Context // done once the server exits

	repo     *repository // found by the first call that can
	settings *config     // as the last call read it
	lines    []string    // for the person, at the next hook call
	causes   map[string]string
	pause    *pause // nil while the session is not paused
	saidNo   bool   // the person was told that Slack stays stopped
	saidWhy  bool   // the person was told of a dialog that could not be shown

	currentSession
}

// currentSession is what belongs to one session ID.
type currentSession struct {
	id    string
	cwd   string // of the last call
	title string // the last one that was not empty
	route *route // stays on one channel for the session's life

	recalled    bool         // the session's file was looked for
	state       sessionState // ThreadTS is empty until the session has a thread
	greeting    string       // what a resumed session has still to post
	relayUnsaid bool         // the relay level was set before there was a thread to say so in

	turnOpen bool
	stream   *threadStream // nil while nothing is subscribed or tries to be
	held     []personReply

	// Each is the ts of a reply, or of a post of the session's own before which no
	// reply counts: the root message, or the one that ends a pause.
	seen    string // the newest that arrived; a new subscription starts after it
	settled string // the newest that was delivered, taken as a verdict or dropped

	unposted []permissionRequest // waiting for the thread
	pending  []pendingPermission
}

// threadStream is a subscription to the session's thread that is tried again
// when it ends.
type threadStream struct {
	stop     context.CancelFunc
	approved channelRecord
}

// pause is the time in which the session posts nothing. It starts when the route's
// channel turns out not to be approved. Once the channel is approved again, it
// lasts until the thread, if there is one, was told.
type pause struct {
	of   route // as it was when the pause started
	over bool  // the channel is approved again, and only the thread was not told yet
}

type personReply struct {
	User string `json:"user"`
	Text string `json:"text"`
	TS   string `json:"ts"`
}

type permissionRequest struct {
	ID          string `json:"request_id"`
	Tool        string `json:"tool_name"`
	Description string `json:"description"`
	Preview     string `json:"input_preview"`
}

// pendingPermission is a request that nobody has answered, with its message in
// the thread.
type pendingPermission struct {
	id   string
	tool string
	ts   string
}

func newConversation(ctx context.Context, server *sessionServer) *conversation {
	return &conversation{server: server, ctx: ctx, causes: map[string]string{}}
}

// sync is the sync tool. It returns the lines for the person.
func (c *conversation) sync(call hookCall) []string {
	c.begin(call)
	c.turnOpen = true
	if call.SessionTitle != "" && call.SessionTitle != titlePlaceholder {
		c.title = oneLine(call.SessionTitle)
	}
	if c.prepare() == nil {
		c.rename()
	}
	return c.takeLines()
}

// post is the post tool. It returns the lines for the person. Its caller calls
// deliverHeld next.
func (c *conversation) post(call hookCall) []string {
	c.begin(call)
	c.turnOpen = false
	var running []json.RawMessage
	// A text that is no array names no running work.
	_ = json.Unmarshal([]byte(call.BackgroundTasks), &running)
	if c.prepare() == nil {
		c.postTurn(call.Text, len(running))
	}
	if len(running) == 0 {
		for _, request := range c.pending {
			c.rewritePrompt(request, "Answered at the terminal: "+request.tool)
		}
		c.pending = nil
	}
	return c.takeLines()
}

func (c *conversation) postTurn(text string, running int) {
	if strings.TrimSpace(text) == "" || c.relayLevel() == relayDecisions && !c.settings.holdsDecision(text) {
		return
	}
	text = toMrkdwn(text)
	if running > 0 {
		text = strings.TrimRight(text, "\n") + fmt.Sprintf("\n_Still working: %d in the background._", running)
	}
	for _, message := range splitMessage(text) {
		if _, err := c.say(message, nil); err != nil {
			return
		}
	}
}

func (c *conversation) relayLevel() string {
	for _, level := range []string{c.state.Relay, c.route.relay} {
		if level != "" {
			return level
		}
	}
	return c.settings.relay
}

// setRelay is the set_relay tool.
func (c *conversation) setRelay(level string) error {
	err := c.prepare()
	if err != nil && !errors.Is(err, errPaused) && !errors.Is(err, errNoSession) {
		return err
	}
	c.state.Relay = level
	if c.state.ThreadTS == "" {
		c.relayUnsaid = true
		return nil
	}
	if err := c.save(); err != nil {
		return err
	}
	if c.pause != nil {
		return nil
	}
	if err := c.sayRelay(); err != nil && !errors.Is(err, errPaused) {
		return fmt.Errorf("the level is now %s, but the thread was not told: %w", level, err)
	}
	return nil
}

func (c *conversation) sayRelay() error {
	_, err := c.say("Relay: "+c.state.Relay+".", nil)
	return err
}

// errNoSession means that no hook call has named the session yet.
var errNoSession = errors.New("the call names no session")

// begin makes the session of a hook call the current one. It ends the one before
// it, whose place the new one takes in the same server.
func (c *conversation) begin(call hookCall) {
	c.cwd = call.CWD
	if call.SessionID == "" {
		_ = c.note(stateFailure, errNoSession)
		return
	}
	if call.SessionID == c.id {
		return
	}
	if c.id == "" {
		c.id = call.SessionID
		return
	}
	_ = c.note(postFailure, c.end(c.ctx))
	c.currentSession = currentSession{id: call.SessionID, cwd: call.CWD}
}

// end ends the session as a clean exit does.
func (c *conversation) end(ctx context.Context) error {
	if c.state.ThreadTS == "" || c.greeting != "" {
		c.stopListening()
		return nil
	}
	var err error
	if c.pause == nil {
		_, err = c.send(ctx, about(*c.route, opEnd, c.state.ThreadTS, endedText))
	}
	c.stopListening()
	c.state.Ended = endedClean
	return errors.Join(err, c.save())
}

// prepare reads the config again and brings the session's thread and its
// subscription up to date. With an error, nothing can be posted.
func (c *conversation) prepare() error {
	if err := c.note(configFailure, c.readRoute()); err != nil {
		return err
	}
	if c.id == "" {
		if !c.route.isApproved() {
			c.startPause(c.unapproved())
			return errPaused
		}
		return errNoSession
	}
	if err := c.note(stateFailure, c.recall()); err != nil {
		return err
	}
	switch {
	case c.pause != nil:
		if !c.route.isApproved() || !c.pause.over && c.route.sameApproval(c.pause.of) {
			return errPaused
		}
		c.endPause()
	case !c.route.isApproved():
		c.startPause(c.unapproved())
	}
	if c.pause != nil {
		return errPaused
	}
	return c.openThread()
}

func (c *conversation) unapproved() string {
	return fmt.Sprintf("the channel of route `%s` is not approved", c.route.key)
}

// readRoute reads the config and the route of the session's repository. A route
// that has moved to another channel, or is gone, stays as it was.
func (c *conversation) readRoute() error {
	if c.repo == nil {
		repo, err := projectRepository()
		if err != nil {
			return err
		}
		c.repo = &repo
	}
	loaded, err := loadConfig()
	if err != nil {
		return err
	}
	found, err := loaded.routeFor(*c.repo)
	if c.route == nil {
		if err != nil {
			return err
		}
		c.route = &found
		if c.pause != nil && !c.pause.of.reaches(found) {
			c.pause = nil
		}
	} else if err == nil && found.reaches(*c.route) {
		c.route = &found
	}
	c.settings = loaded
	return nil
}

// recall reads the session's file, once per session. With a thread in the
// route's channel the session resumes there.
func (c *conversation) recall() error {
	if c.recalled {
		return nil
	}
	state, err := loadSessionState(c.id)
	if err != nil && !startsAnew(err) {
		return err
	}
	c.recalled = true
	if c.state.Relay != "" {
		state.Relay = c.state.Relay
	}
	if err != nil || state.Workspace != c.route.workspace || state.Channel != c.route.channel {
		c.state = sessionState{Workspace: c.route.workspace, Channel: c.route.channel, Relay: state.Relay}
		return nil
	}
	c.state = state
	c.seen, c.settled = state.LastReplyTS, state.LastReplyTS
	c.greeting = contactBackText
	if state.Ended == endedClean {
		c.greeting = resumedText
	}
	return nil
}

// openThread makes sure that the session has a thread, that the thread knows the
// session is there, and that the session listens to it.
func (c *conversation) openThread() error {
	if c.state.ThreadTS == "" {
		name := c.threadName()
		posted, err := c.request(postFailure, about(*c.route, opPost, "", c.rootText(name)))
		if err != nil {
			return err
		}
		c.state.ThreadTS, c.state.Name, c.state.LastReplyTS = posted.TS, name, posted.TS
		c.seen, c.settled = posted.TS, posted.TS
		_ = c.save() // The person is told of a failure.
	}
	if err := c.greet(); err != nil {
		return err
	}
	c.listen()
	if c.relayUnsaid {
		if err := c.sayRelay(); err != nil {
			return err
		}
		c.relayUnsaid = false
	}
	unposted := c.unposted
	c.unposted = nil
	for _, asked := range unposted {
		c.postPrompt(asked)
	}
	if c.pause != nil {
		return errPaused
	}
	return nil
}

// greet says in the thread of a resumed session that the session is back.
func (c *conversation) greet() error {
	if c.greeting == "" {
		return nil
	}
	if _, err := c.say(c.greeting, nil); err != nil {
		return err
	}
	c.greeting, c.state.Ended = "", ""
	_ = c.save() // The person is told of a failure.
	return nil
}

func (c *conversation) threadName() string {
	name := c.title
	if name == "" {
		name = filepath.Base(c.cwd)
	}
	if prefix := c.settings.threadPrefix; prefix != "" {
		name = prefix + ": " + name
	}
	return oneLine(name)
}

func (c *conversation) rootText(name string) string {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown host"
	}
	return "*" + escapeMrkdwn(name) + "*\n" + escapeMrkdwn(filepath.Base(c.cwd)+" · "+host)
}

// rename rewrites the root message when the thread has another name now.
func (c *conversation) rename() {
	name := c.threadName()
	if name == c.state.Name {
		return
	}
	if c.update(c.state.ThreadTS, c.rootText(name), nil) == nil {
		c.state.Name = name
		_ = c.save() // The person is told of a failure.
	}
}

// save writes the session's file once the session has a thread.
func (c *conversation) save() error {
	if c.state.ThreadTS == "" {
		return nil
	}
	return c.note(stateFailure, saveSessionState(c.id, c.state))
}

// say posts a message in the session's thread.
func (c *conversation) say(text string, blocks []block) (slackMessage, error) {
	return c.request(postFailure, withBlocks(about(*c.route, opPost, c.state.ThreadTS, text), blocks))
}

// update rewrites a message.
func (c *conversation) update(ts, text string, blocks []block) error {
	request := withBlocks(about(*c.route, opUpdate, "", text), blocks)
	request.TS = ts
	_, err := c.request(updateFailure, request)
	return err
}

// request has the hub carry out a request about the channel, unless the session
// is paused. An answer that the channel changed starts a pause.
func (c *conversation) request(kind string, request hubRequest) (slackMessage, error) {
	if c.pause != nil {
		return slackMessage{}, errPaused
	}
	sent, err := c.send(c.ctx, request)
	if changed, is := isChannelChanged(err); is {
		c.startPause(changed)
		return sent, errPaused
	}
	return sent, c.note(kind, err)
}

func (c *conversation) send(ctx context.Context, request hubRequest) (slackMessage, error) {
	hub, err := c.server.hub()
	if err != nil {
		return slackMessage{}, err
	}
	return hub.message(ctx, request)
}

// isChannelChanged reports whether an error says that the channel is no longer
// what the person approved, and returns what changed.
func isChannelChanged(err error) (string, bool) {
	var failure *wireError
	if !errors.As(err, &failure) || failure.Code != codeChannelChanged {
		return "", false
	}
	return strings.TrimSuffix(failure.Message, "; "+askForDialog), true
}

// note keeps a line for the person when no kind of failure has the cause err yet,
// and returns err. Once the server exits it keeps none.
func (c *conversation) note(kind string, err error) error {
	switch {
	case err == nil:
		delete(c.causes, kind)
	case c.ctx.Err() == nil:
		cause := err.Error()
		known := false
		for _, other := range c.causes {
			known = known || other == cause
		}
		c.causes[kind] = cause
		if !known {
			c.tell(cause)
		}
	}
	return err
}

func (c *conversation) tell(text string) { c.lines = append(c.lines, personLine(text)) }

func (c *conversation) takeLines() []string {
	lines := c.lines
	c.lines = nil
	return lines
}

// startPause stops everything between the session and Slack, and asks the person
// to approve the channel. why says what is wrong with it.
func (c *conversation) startPause(why string) {
	if c.pause != nil {
		return
	}
	paused := &pause{of: *c.route}
	c.pause = paused
	if c.stream != nil {
		// The hub has ended the stream if its approval is the wrong one. If not,
		// the hub must not take its end for the end of the session.
		of := *c.route
		of.record = c.stream.approved
		c.stopListening()
		_, _ = c.send(c.ctx, about(of, opEnd, c.state.ThreadTS, "")) // Without a hub there is nothing to drop.
	}
	c.held, c.unposted = nil, nil
	c.settle(c.seen)

	if err := c.readRoute(); err != nil {
		c.dialogFailed(paused, why, err)
		return
	}
	if c.route.isApproved() && !c.route.sameApproval(paused.of) {
		c.endPause()
		return
	}
	of := *c.route
	go func() {
		answer, _, err := c.server.approve(of)
		c.server.jobs.add(func() {
			switch {
			case err != nil:
				c.dialogFailed(paused, why, err)
			case answer != notApproved:
				c.approved(of)
			case c.pause == paused && !c.saidNo:
				c.saidNo = true
				c.tell(notNowLine)
			}
		})
	}()
}

func (c *conversation) dialogFailed(of *pause, why string, err error) {
	if c.pause == of && !c.saidWhy {
		c.saidWhy = true
		c.tell(fmt.Sprintf("%s; %s (%s)", why, stoppedEnding, err))
	}
}

// approved acts on the approval of a route in this session.
func (c *conversation) approved(of route) {
	if c.route == nil || !strings.EqualFold(of.key, c.route.key) || !of.reaches(*c.route) ||
		c.note(configFailure, c.readRoute()) != nil || !c.route.isApproved() {
		return
	}
	if c.pause != nil {
		c.endPause()
	} else if c.stream != nil {
		c.listen()
	}
}

// endPause ends the pause and tells the thread. What people wrote before that
// message is never delivered. A session without a thread gets one at its next
// call instead.
func (c *conversation) endPause() {
	paused := c.pause
	c.pause = nil
	if c.state.ThreadTS == "" {
		return
	}
	err := c.greet()
	var posted slackMessage
	if err == nil {
		posted, err = c.say(approvedText, nil)
	}
	if err != nil {
		if c.pause == nil { // The next call tries again.
			paused.over = true
			c.pause = paused
		}
		return
	}
	c.seen = posted.TS
	c.settle(posted.TS)
	c.listen()
}

// listen subscribes to the thread with the route's approval, unless that is what
// the session does already.
func (c *conversation) listen() {
	if c.stream != nil && c.stream.approved == c.route.record {
		return
	}
	c.stopListening()
	hub, err := c.server.hub()
	if c.note(streamFailure, err) != nil {
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	stream := &threadStream{stop: cancel, approved: c.route.record}
	c.stream = stream
	request := about(*c.route, opSubscribe, c.state.ThreadTS, "")
	request.After, request.Final = c.seen, &finalReply{contactLostText}
	go c.follow(ctx, hub, request, stream)
}

func (c *conversation) stopListening() {
	if c.stream != nil {
		c.stream.stop()
		c.stream = nil
	}
}

// follow keeps the session subscribed until ctx ends, the channel changes or the
// hub refuses the session's version. It runs beside the jobs, and hands them
// what it gets.
func (c *conversation) follow(ctx context.Context, hub *hubClient, request hubRequest, stream *threadStream) {
	add := func(job func()) {
		c.server.jobs.add(func() {
			if c.stream == stream {
				job()
			}
		})
	}
	var retry backoff
	opened := func() {
		retry = backoff{}
		add(func() { _ = c.note(streamFailure, nil) })
	}
	handle := func(event hubEvent) {
		switch event.name {
		case eventMessage:
			var reply personReply
			if err := json.Unmarshal(event.data, &reply); err != nil {
				add(func() { _ = c.note(eventFailure, fmt.Errorf("reading a reply from Slack: %w", err)) })
				return
			}
			request.After = newestTS(request.After, reply.TS)
			add(func() { c.receiveReply(reply) })
		case eventInteractive:
			add(func() { c.receiveClick(event.data) })
		case eventLost:
			add(func() { c.tell(slackLostLine) })
		case eventReestablished:
			add(func() { c.tell(slackBackLine) })
		}
	}
	for {
		err := hub.follow(ctx, request, opened, handle)
		if ctx.Err() != nil {
			return
		}
		if changed, is := isChannelChanged(err); is {
			add(func() {
				c.stopListening()
				c.startPause(changed)
			})
			return
		}
		wait := hubRetryPause
		if !errors.Is(err, errStreamEnded) && !errors.Is(err, errNoAnswer) {
			add(func() { _ = c.note(streamFailure, err) })
			wait = retry.next(err)
		}
		if hub.refused.Load() != nil {
			return
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
	}
}

func newestTS(a, b string) string {
	if compareTS(a, b) < 0 {
		return b
	}
	return a
}

// verdictPattern matches a reply that answers a permission request.
var verdictPattern = regexp.MustCompile(`(?i)^\s*(y|yes|n|no)\s+([a-km-z]{5})\s*$`)

// receiveReply takes a person's reply: as a verdict, as input at once, or as
// input once the turn has ended.
func (c *conversation) receiveReply(reply personReply) {
	c.seen = newestTS(c.seen, reply.TS)
	if verdict := verdictPattern.FindStringSubmatch(reply.Text); verdict != nil {
		if c.decide(strings.ToLower(verdict[2]), strings.EqualFold(verdict[1][:1], "y"), reply.User) {
			c.settle(reply.TS)
			return
		}
	}
	if c.turnOpen {
		c.held = append(c.held, reply)
		_, _ = c.say(heldText, nil) // The person is told of a failure.
		return
	}
	c.deliver(reply)
}

// deliverHeld delivers the held replies to a session whose turn has ended.
func (c *conversation) deliverHeld() {
	for len(c.held) > 0 {
		reply := c.held[0]
		c.held = c.held[1:]
		c.deliver(reply)
	}
}

// deliver hands a reply to Claude Code, which then starts a turn. When none
// starts, the thread is told.
func (c *conversation) deliver(reply personReply) {
	before := c.server.syncs.Load()
	c.server.notify(channelMethod, map[string]any{
		"content": unescapeMrkdwn(reply.Text),
		"meta":    map[string]string{"user": reply.User, "ts": reply.TS},
	})
	c.settle(reply.TS)
	session := c.id
	time.AfterFunc(deliveryWait, func() {
		if c.server.syncs.Load() != before {
			return
		}
		c.server.jobs.add(func() {
			if c.id == session {
				_, _ = c.say(undeliveredText, nil) // The person is told of a failure.
			}
		})
	})
}

// settle records that a reply was delivered, taken as a verdict or dropped, or
// that no reply before a post of the session's own counts. The session's file
// never names a ts that is newer than a held reply, which a resumed session has
// still to get.
func (c *conversation) settle(ts string) {
	c.settled = newestTS(c.settled, ts)
	last := c.settled
	if len(c.held) > 0 && compareTS(c.held[0].TS, last) <= 0 {
		return
	}
	if last != c.state.LastReplyTS {
		c.state.LastReplyTS = last
		_ = c.save() // The person is told of a failure.
	}
}

// askPermission takes a permission request from Claude Code.
func (c *conversation) askPermission(asked permissionRequest) {
	switch {
	case c.pause != nil:
	case c.state.ThreadTS == "" || c.greeting != "":
		c.unposted = append(c.unposted, asked)
	default:
		c.postPrompt(asked)
	}
}

func (c *conversation) postPrompt(asked permissionRequest) {
	tool := escapeMrkdwn(oneLine(asked.Tool))
	text := fmt.Sprintf(`Permission requested: %s. Reply "yes %s" or "no %[2]s".`, tool, asked.ID)
	posted, err := c.say(text, promptBlocks(asked, tool))
	if err == nil {
		c.pending = append(c.pending, pendingPermission{asked.ID, tool, posted.TS})
	}
}

// receiveClick takes a click on a button of a permission request.
func (c *conversation) receiveClick(payload []byte) {
	var click struct {
		Type string `json:"type"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(payload, &click); err != nil {
		_ = c.note(eventFailure, fmt.Errorf("reading a click from Slack: %w", err))
		return
	}
	if click.Type != "block_actions" {
		return
	}
	for _, action := range click.Actions {
		if action.ActionID == allowAction || action.ActionID == denyAction {
			c.decide(action.Value, action.ActionID == allowAction, click.User.ID)
		}
	}
}

// decide hands a verdict on a pending request to Claude Code and shows it in the
// thread. It returns false when the request is not pending.
func (c *conversation) decide(id string, allow bool, user string) bool {
	at := slices.IndexFunc(c.pending, func(request pendingPermission) bool { return request.id == id })
	if at < 0 {
		return false
	}
	request := c.pending[at]
	c.pending = slices.Delete(c.pending, at, at+1)
	behavior, did := "deny", "Denied"
	if allow {
		behavior, did = "allow", "Allowed"
	}
	c.server.notify(permissionMethod, map[string]string{"request_id": id, "behavior": behavior})
	c.rewritePrompt(request, fmt.Sprintf("%s by <@%s>: %s", did, user, request.tool))
	return true
}

// rewritePrompt puts one line in place of a permission request.
func (c *conversation) rewritePrompt(request pendingPermission, line string) {
	_ = c.update(request.ts, line, []block{section(line)}) // The person is told of a failure.
}
