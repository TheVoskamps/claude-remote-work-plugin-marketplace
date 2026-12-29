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
	"unicode"
)

// Texts that a session's thread shows.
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

// Texts for the person at the terminal.
const (
	slackLostLine = "Contact with Slack lost."
	slackBackLine = "Contact with Slack reestablished."
	notNowLine    = "Slack stays stopped for this session. To change that, ask Claude to open the approval dialog."
	stoppedEnding = "Slack is stopped for this session; " + askForDialog
)

// errPaused means that a call met a pause, which can be over by now. startPause
// sees to what the person is told of a pause, so this error is never given to
// note.
var errPaused = errors.New("slack is stopped for this session until its channel is approved; " + askForDialog)

// The kinds of failure. The person does not read a failure again for as long as
// its kind keeps the same cause.
const (
	configFailure = "config"
	callFailure   = "call"
	postFailure   = "post"
	updateFailure = "update"
	streamFailure = "stream"
	eventFailure  = "event"
	recallFailure = "recall"
	saveFailure   = "save"
)

// conversation holds a session's conversation in its Slack thread. While the
// server's jobs run, only they may use what changes in it.
type conversation struct {
	server *sessionServer
	ctx    context.Context // done once the server exits

	repo     *repository // found by the first call that can
	settings *config     // nil until a route is found
	lines    []string    // for the person, at the end of a hook call
	causes   map[string]string
	pause    *pause // nil while the session is not paused
	resumes  int    // how many times endPause has told a thread that its pause is over
	saidNo   bool   // the person was told that Slack stays stopped
	saidWhy  bool   // the person was told why Slack is stopped

	currentSession
}

// currentSession is what belongs to one session ID.
type currentSession struct {
	id    string
	cwd   string // of the last hook call
	title string // the last one given
	route *route // stays on one channel once it is set

	recalled    bool         // recall has nothing left to do
	state       sessionState // ThreadTS is empty until the session has a thread
	greeting    string       // what a resumed session has still to post
	relayUnsaid bool         // openThread has still to say the relay level

	turnOpen bool
	stream   *threadStream // set by listen, cleared by stopListening
	held     []personReply
	owed     int // the answers to delivered replies that are still to come

	// Each is a time as in the ts of a message, though no message need have it, and
	// is empty until the session has a thread.
	seen    string // listen subscribes to the replies after it
	settled string // settle only ever raises it

	unposted []permissionRequest // waiting for openThread
	pending  []pendingPermission
}

// threadStream is a run of follow for the session's thread.
type threadStream struct {
	stop     context.CancelFunc
	approved channelRecord
	next     *threadStream // the one that listen put in its place
}

// leadsTo reports whether only calls of listen lie between the stream and another
// one, or the two are the same.
func (s *threadStream) leadsTo(other *threadStream) bool {
	for ; s != nil; s = s.next {
		if s == other {
			return true
		}
	}
	return false
}

// pause is a time in which the session posts nothing.
type pause struct {
	of   route // as it was when the pause started
	over bool  // endPause could not tell the thread, and has to be tried again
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

// pendingPermission is a request that a verdict from the thread can still answer,
// with its message there.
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
		// A turn that leaves work running can say no more than that the answer is to come.
		c.owed = max(c.owed-1, 0)
	}
	return c.takeLines()
}

func (c *conversation) postTurn(text string, running int) {
	if strings.TrimSpace(text) == "" || !c.relays(text) {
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

// relays reports whether the relay level lets a turn with the text reach the
// thread.
func (c *conversation) relays(text string) bool {
	return c.relayLevel() == relayTurns || c.owed > 0 || endsOnQuestion(text) || c.settings.holdsDecision(text)
}

// endsOnQuestion reports whether the last line of a text that is not blank ends
// with a question mark, not counting the spaces, quotation marks, closing brackets
// and Markdown marks after it.
func endsOnQuestion(text string) bool {
	text = strings.TrimSpace(text)
	line := text[strings.LastIndex(text, "\n")+1:]
	return strings.HasSuffix(strings.TrimRightFunc(line, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.In(r, unicode.Pe, unicode.Pi, unicode.Pf) || strings.ContainsRune("\"'*_~`", r)
	}), "?")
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
	c.relayUnsaid = c.relayUnsaid || c.state.ThreadTS == ""
	if err := c.save(); err != nil {
		return err
	}
	if c.state.ThreadTS == "" || c.pause != nil {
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

// errNoSession means that the session's ID is missing.
var errNoSession = errors.New("the call names no session")

// begin makes the session that a hook call names the current one, and ends any
// other that was.
func (c *conversation) begin(call hookCall) {
	c.cwd = call.CWD
	if call.SessionID == "" {
		_ = c.note(callFailure, errNoSession)
		return
	}
	_ = c.note(callFailure, nil)
	if call.SessionID == c.id {
		return
	}
	if c.id == "" {
		c.id = call.SessionID
		return
	}
	_ = c.end(c.ctx) // note has seen to a failure.
	c.currentSession = currentSession{id: call.SessionID, cwd: call.CWD}
}

// end ends the current session, when another takes its place or the server got a
// signal. A thread that has still to get the greeting is not told.
func (c *conversation) end(ctx context.Context) error {
	if c.state.ThreadTS == "" {
		c.stopListening()
		return nil
	}
	var err error
	if c.pause == nil && c.greeting == "" {
		_, err = c.send(ctx, about(*c.route, opEnd, c.state.ThreadTS, endedText))
		_ = c.note(postFailure, err)
	}
	c.stopListening()
	c.state.Ended = endedClean
	return errors.Join(err, c.save())
}

// prepare reads the config again. Without an error, the session then has a thread
// to post in and is not paused.
func (c *conversation) prepare() error {
	// A session that the hub has refused may send nothing that would tell of it.
	if hub, err := c.server.hub(); err == nil {
		if refused := hub.refused.Load(); refused != nil {
			_ = c.note(postFailure, refused)
		}
	}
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
	if err := c.note(recallFailure, c.recall()); err != nil {
		return err
	}
	switch {
	case c.pause == nil:
		if !c.route.isApproved() {
			c.startPause(c.unapproved())
		}
	case c.route.isApproved() && (c.pause.over || !c.route.sameApproval(c.pause.of)):
		c.endPause()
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

// recall reads the session's file, unless it has already done so. With a thread in
// the route's channel the session resumes there.
func (c *conversation) recall() error {
	if c.recalled {
		return nil
	}
	state, err := loadSessionState(c.id)
	if err != nil && !startsAnew(err) {
		return err
	}
	c.recalled = true
	unsaved := c.state.Relay != "" // set_relay came before the session's ID
	if unsaved {
		state.Relay = c.state.Relay
	}
	if err != nil || state.ThreadTS == "" || state.Workspace != c.route.workspace || state.Channel != c.route.channel {
		c.relayUnsaid = c.relayUnsaid || state.ThreadTS == "" && state.Relay != ""
		c.state = sessionState{Workspace: c.route.workspace, Channel: c.route.channel, Relay: state.Relay}
	} else {
		c.state = state
		c.seen, c.settled = state.LastReplyTS, state.LastReplyTS
		c.greeting = contactBackText
		if state.Ended == endedClean {
			c.greeting = resumedText
		}
		if c.pause != nil && !state.Paused {
			c.state.Paused, unsaved = true, true
		}
	}
	if unsaved {
		_ = c.save() // note has seen to a failure.
	}
	return nil
}

// openThread starts a thread when the session has none, and then greets, listens
// and posts what waited for the thread.
func (c *conversation) openThread() error {
	if c.state.ThreadTS == "" {
		name := c.threadName()
		posted, err := c.request(postFailure, about(*c.route, opPost, "", c.rootText(name)))
		if err != nil {
			return err
		}
		c.state.ThreadTS, c.state.Name, c.state.LastReplyTS = posted.TS, name, posted.TS
		c.seen, c.settled = posted.TS, posted.TS
		_ = c.save() // note has seen to a failure.
	}
	if c.state.Paused { // The session ended or died in a pause, which greet ends.
		if err := c.dropClicks(); err != nil {
			return err
		}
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

// greet posts the greeting, if there is one still to post. When c.state records a
// pause, that ends the pause there, and no reply from before is delivered.
func (c *conversation) greet() error {
	if c.greeting == "" {
		return nil
	}
	posted, err := c.say(c.greeting, nil)
	if err != nil {
		return err
	}
	c.greeting, c.state.Ended = "", ""
	if c.state.Paused {
		c.skip(posted.TS, false)
		return nil
	}
	_ = c.save() // note has seen to a failure.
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
		_ = c.save() // note has seen to a failure.
	}
}

// save writes the session's file once the session has an ID, and a thread or a
// relay level of its own.
func (c *conversation) save() error {
	if c.id == "" || c.state.ThreadTS == "" && c.state.Relay == "" {
		return nil
	}
	return c.note(saveFailure, saveSessionState(c.id, c.state))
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

// startPause starts a pause, unless there is one, and tries to get the channel
// approved. why says what is wrong with the channel.
func (c *conversation) startPause(why string) {
	if c.pause != nil {
		return
	}
	paused := &pause{of: *c.route}
	c.pause = paused
	c.unposted = nil
	c.skip(c.seen, c.state.ThreadTS != "")
	ending, toSend := paused.of, c.state.ThreadTS != "" && paused.of.isApproved()
	if c.stream != nil {
		// The request names the stream's approval, since the route may have none.
		ending.record, toSend = c.stream.approved, true
		c.stopListening()
	}
	if toSend {
		// The hub must not take the end of a stream for the end of the session, nor keep
		// clicks for the stream after the pause.
		_, _ = c.send(c.ctx, about(ending, opEnd, c.state.ThreadTS, "")) // A failure does not hold up the pause.
	}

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

// dialogFailed tells the person why Slack is stopped, once, when reading the route
// or asking for its approval failed.
func (c *conversation) dialogFailed(of *pause, why string, err error) {
	if c.pause != of || c.saidWhy {
		return
	}
	c.saidWhy = true
	line := why + "; " + stoppedEnding
	var refusal *versionRefusal
	if !errors.As(err, &refusal) || refusal.isOutdated() { // prepare tells any other refusal.
		line += fmt.Sprintf(" (%s)", err)
	}
	c.tell(line)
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

// endPause ends the pause once it has told the thread, if there is one, and then
// listens for the replies after that message.
func (c *conversation) endPause() {
	paused, resumes := c.pause, c.resumes
	c.pause = nil
	if c.state.ThreadTS == "" {
		return
	}
	err := c.dropClicks()
	if err == nil {
		err = c.greet()
	}
	var posted slackMessage
	if err == nil {
		posted, err = c.say(approvedText, nil)
	}
	if err != nil {
		// Another endPause within the failed post can have told the thread.
		if c.pause == nil && c.resumes == resumes { // A later call can then try again.
			paused.over = true
			c.pause = paused
			c.state.Paused = true // greet may have cleared it.
			_ = c.save()          // note has seen to a failure.
		}
		return
	}
	c.resumes++
	c.skip(posted.TS, false)
	c.listen()
}

// dropClicks has the hub drop the clicks that it keeps for the thread's next stream.
func (c *conversation) dropClicks() error {
	_, err := c.request(postFailure, about(*c.route, opEnd, c.state.ThreadTS, ""))
	return err
}

// skip drops the held replies and records that no reply up to ts needs delivery,
// and whether the session is paused.
func (c *conversation) skip(ts string, paused bool) {
	c.held = nil
	c.seen, c.settled = ts, ts
	c.state.LastReplyTS, c.state.Paused = ts, paused
	_ = c.save() // note has seen to a failure.
}

// listen has follow subscribe to the thread with the route's approval, unless
// c.stream was made with that approval.
func (c *conversation) listen() {
	if c.stream != nil && c.stream.approved == c.route.record {
		return
	}
	hub, err := c.server.hub()
	if c.note(streamFailure, err) != nil {
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	stream := &threadStream{stop: cancel, approved: c.route.record}
	if c.stream != nil {
		c.stream.next = stream
	}
	c.stopListening()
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

// follow subscribes to the thread, again each time that ends, until ctx ends, the
// channel changes or the hub refuses the session for good. It runs beside the
// jobs, and hands them what it gets.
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
			// The next stream brings a reply again that this one had, but not a click.
			c.server.jobs.add(func() {
				if stream.leadsTo(c.stream) {
					c.receiveClick(event.data)
				}
			})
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

// receiveReply takes a person's reply as a verdict, holds it while a turn is open,
// or delivers it.
func (c *conversation) receiveReply(reply personReply) {
	c.seen = newestTS(c.seen, reply.TS)
	if verdict := verdictPattern.FindStringSubmatch(reply.Text); verdict != nil {
		if c.decide(strings.ToLower(verdict[2]), strings.EqualFold(verdict[1][:1], "y"), reply.User, reply.TS) {
			return
		}
	}
	if c.turnOpen {
		c.held = append(c.held, reply)
		c.settle(c.settled)         // Slack can deliver a reply after a newer one that is settled.
		_, _ = c.say(heldText, nil) // note or startPause has seen to a failure.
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

// deliver hands a reply to Claude Code, which is to start a turn for it. When no
// turn starts within deliveryWait, a session that is still the current one tries
// to tell the thread.
func (c *conversation) deliver(reply personReply) {
	before := c.server.syncs.Load()
	c.server.notify(channelMethod, map[string]any{
		"content": unescapeMrkdwn(reply.Text),
		"meta":    map[string]string{"user": reply.User, "ts": reply.TS},
	})
	c.owed++
	c.settle(reply.TS)
	session := c.id
	time.AfterFunc(deliveryWait, func() {
		if c.server.syncs.Load() != before {
			return
		}
		c.server.jobs.add(func() {
			if c.id == session {
				_, _ = c.say(undeliveredText, nil) // note or startPause has seen to a failure.
			}
		})
	})
}

// settle records that the replies up to ts, but for the held ones, need no
// delivery. The session's file keeps a time before the oldest held reply, since a
// resumed session has still to get that reply. It then also gets again the replies
// that are newer than that one and were delivered or taken as a verdict before it.
func (c *conversation) settle(ts string) {
	c.settled = newestTS(c.settled, ts)
	last := c.settled
	for _, reply := range c.held {
		if compareTS(reply.TS, last) <= 0 {
			last = beforeTS(reply.TS)
		}
	}
	if last != c.state.LastReplyTS {
		c.state.LastReplyTS = last
		_ = c.save() // note has seen to a failure.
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
			c.decide(action.Value, action.ActionID == allowAction, click.User.ID, "")
		}
	}
}

// decide hands a verdict on a pending request to Claude Code and shows it in the
// thread. ts is the time of the reply that gave the verdict, or empty for a click.
// It returns false when the request is not pending.
func (c *conversation) decide(id string, allow bool, user, ts string) bool {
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
	if ts != "" {
		// The rewrite can take long, and a session that dies during it would get the reply again.
		c.settle(ts)
	}
	c.rewritePrompt(request, fmt.Sprintf("%s by <@%s>: %s", did, user, request.tool))
	return true
}

// rewritePrompt puts one line in place of a permission request.
func (c *conversation) rewritePrompt(request pendingPermission, line string) {
	_ = c.update(request.ts, line, []block{section(line)}) // note or startPause has seen to a failure.
}
