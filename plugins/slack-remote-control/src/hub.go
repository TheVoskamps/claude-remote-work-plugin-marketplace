package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"
	"time"
)

const (
	maxRequestBytes = 1 << 20
	// bodyTimeout bounds reading a request, so that a client that sends none
	// cannot hold up a drain.
	bodyTimeout = 10 * time.Second
	// flushTimeout bounds how long a drained hub waits for its last answers
	// to leave.
	flushTimeout = time.Second
)

// hub serves every workspace's requests over one listening socket.
type hub struct {
	slack        *slackClient
	dir          string // the state directory
	tokens       map[string]tokenPair
	idleTimeout  time.Duration
	olderClients olderClients
	starter      string
	log          *log.Logger // a text from a client or Slack that can hold a line break is logged with %q
	listener     net.Listener

	channels turns // one post at a time per channel
	checks   turns // one token check at a time per workspace

	drained   context.Context // done once the hub drains
	drain     context.CancelFunc
	drainOnce sync.Once

	mu             sync.Mutex
	lastLeft       *sync.Cond          // signalled when open falls to 0
	checked        map[string]bool     // the workspaces whose pair Slack accepted
	openings       map[string]*opening // by workspace; nil while nothing connects
	subscriptions  map[*subscription]bool
	finals         map[thread]*waitingFinal
	suspended      map[thread]bool // the threads that get no other notice that a version is not served
	draining       bool
	open           int // open requests, messages the hub itself has still to post, and waits in finals
	connections    int
	idleSince      time.Time
	idleFor        time.Duration
	idleTimer      *time.Timer
	leaveWhenAlone bool // the starting client's pair was missing or refused
}

// errSuperseded means that a hub of a higher version has to run, so that this
// one must not.
var errSuperseded = errors.New("a newer version has taken over")

// runHub is the `hub` command. It reports to the client that started it on
// stdout: hubReady, serveHub's error, or nothing when another hub holds the lock
// or a hub of a higher version has to run.
func runHub(args []string, stdout io.Writer) error {
	// A client may be gone before its hub reports to it.
	signal.Ignore(syscall.SIGPIPE)
	if _, err := parseArgs(newFlagSet(hubSubcommand), args, 0); err != nil {
		return err
	}
	err := serveHub(stdout)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, errSuperseded) {
		return nil
	}
	if err != nil {
		_, _ = fmt.Fprintln(stdout, oneLine(err.Error()))
	}
	return err
}

// serveHub runs a hub until it has drained. Its error wraps
// syscall.EWOULDBLOCK when another hub holds the lock, and is errSuperseded when
// a hub of a higher version has to run.
func serveHub(stdout io.Writer) error {
	dir, err := stateDir()
	if err != nil {
		return err
	}
	lock, err := lockFile(filepath.Join(dir, hubLockName), false)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()

	// A hub writes this version while it holds the lock, so it is read under it.
	lowest, err := readMinHubVersion(dir)
	if err != nil {
		return err
	}
	if lowest != "" && compareVersions(version, lowest) < 0 {
		return errSuperseded
	}
	loaded, err := loadConfig()
	if err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Clean(filepath.Join(dir, hubLogName)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening the log: %w", err)
	}
	defer func() { _ = logFile.Close() }()

	listener, err := bindSocket(filepath.Join(dir, socketFileName))
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	// The tokens are read after the bind. A `tokens` command that finds no
	// socket has then always stored its pair before this read.
	tokens, err := loadTokens(dir)
	if err != nil {
		return err
	}

	if err := debug.SetCrashOutput(logFile, debug.CrashOptions{}); err != nil {
		return fmt.Errorf("sending crashes to the log: %w", err)
	}
	h := newHub(listener, log.New(logFile, fmt.Sprintf("[%d] ", os.Getpid()), log.LstdFlags|log.Lmsgprefix))
	h.dir = dir
	h.tokens = tokens
	h.idleTimeout = loaded.idleTimeout
	h.olderClients = loaded.olderClients
	h.starter = os.Getenv(starterEnv)

	_, _ = fmt.Fprintln(stdout, hubReady)
	if closer, ok := stdout.(io.Closer); ok {
		_ = closer.Close()
	}
	h.serve()
	return nil
}

// bindSocket listens on path. Only the holder of the hub lock may call it: it
// deletes a socket that a killed hub left behind.
func bindSocket(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("removing a stale socket: %w", err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("binding the socket: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(fmt.Errorf("binding the socket: %w", err), listener.Close())
	}
	return listener, nil
}

func newHub(listener net.Listener, logger *log.Logger) *hub {
	h := &hub{
		slack:         newSlackClient(),
		log:           logger,
		listener:      listener,
		checked:       map[string]bool{},
		openings:      map[string]*opening{},
		subscriptions: map[*subscription]bool{},
		finals:        map[thread]*waitingFinal{},
		suspended:     map[thread]bool{},
	}
	h.lastLeft = sync.NewCond(&h.mu)
	h.drained, h.drain = context.WithCancel(context.Background())
	return h
}

// serve answers requests until the hub has drained.
func (h *hub) serve() {
	h.log.Printf("hub %s started", version)
	// The client that started the hub needs time to send its first request,
	// however short the idle timeout is.
	h.mu.Lock()
	h.startIdling(max(h.idleTimeout, hubWait))
	h.mu.Unlock()

	server := &http.Server{
		Handler:                      h,
		ConnState:                    h.connectionChanged,
		ErrorLog:                     h.log,
		ReadHeaderTimeout:            bodyTimeout,
		DisableGeneralOptionsHandler: true,
	}
	go func() {
		err := server.Serve(h.listener)
		h.beginDrain(fmt.Sprintf("the socket closed: %v", err))
	}()
	<-h.drained.Done()
	h.mu.Lock()
	for h.open > 0 {
		h.lastLeft.Wait()
	}
	h.mu.Unlock()

	// The last answers may still be in the server's buffers.
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		_ = server.Close()
	}
	h.log.Print("hub exited")
}

// beginDrain makes the hub refuse new work, give up what Slack has not been
// sent yet, close its Slack connections, end its streams, and exit. Only its
// first call has an effect.
func (h *hub) beginDrain(reason string) {
	h.mu.Lock()
	h.draining = true
	h.mu.Unlock()
	h.drainOnce.Do(func() {
		h.log.Printf("draining: %s", reason)
		_ = h.listener.Close()
		h.drain()
	})
}

// enter counts a request, or a message the hub itself has still to post, as
// open.
func (h *hub) enter() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.open++
	h.idleTimer.Stop()
}

func (h *hub) isDraining() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.draining
}

// leave ends what enter counted.
func (h *hub) leave() {
	h.mu.Lock()
	h.open--
	if h.open == 0 {
		h.lastLeft.Broadcast()
		if !h.draining {
			h.startIdling(h.idleTimeout)
		}
	}
	h.mu.Unlock()
	h.drainWhenAlone()
}

// startIdling starts the wait after which a hub with no open request drains.
// The caller holds h.mu.
func (h *hub) startIdling(wait time.Duration) {
	h.idleSince, h.idleFor = time.Now(), wait
	h.idleTimer = time.AfterFunc(wait, func() {
		h.mu.Lock()
		// A timer that fired as a request arrived finds a newer idleSince.
		idle := h.open == 0 && !h.draining && time.Since(h.idleSince) >= h.idleFor
		if idle {
			h.draining = true
		}
		h.mu.Unlock()
		if idle {
			h.beginDrain("no request within the idle timeout")
		}
	})
}

// connectionChanged counts connections, and drains a hub that has no more
// reason to live.
func (h *hub) connectionChanged(_ net.Conn, state http.ConnState) {
	h.mu.Lock()
	switch state {
	case http.StateNew:
		h.connections++
	case http.StateClosed:
		h.connections--
	}
	h.mu.Unlock()
	h.drainWhenAlone()
}

// drainWhenAlone drains a hub whose starting client's pair was missing or
// refused, once no client is connected and the hub has no message of its own
// still to post.
func (h *hub) drainWhenAlone() {
	h.mu.Lock()
	alone := h.leaveWhenAlone && h.connections == 0 && h.open == 0 && !h.draining
	if alone {
		h.draining = true
	}
	h.mu.Unlock()
	if alone {
		h.beginDrain("the starting client's tokens are missing or refused")
	}
}

func (h *hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.enter()
	defer h.leave()

	// Another version may use another method or path, so the version comes
	// first.
	clientVersion := r.Header.Get(protocolHeader)
	if versionPattern.MatchString(clientVersion) {
		order := compareVersions(clientVersion, version)
		if order > 0 {
			h.giveWay(w, r, clientVersion)
			return
		}
		if order < 0 && !h.olderClients.serves(version, clientVersion) {
			h.fail(w, r, h.refuseOlder(w, r, clientVersion))
			return
		}
	}
	request, failure := readHubRequest(w, r)
	if failure == nil && h.isDraining() {
		failure = errSendAgain
	}
	if failure != nil {
		h.fail(w, r, failure)
		return
	}
	switch request.Op {
	case opChannel:
		current, failure := h.channel(r.Context(), request)
		if failure != nil {
			h.fail(w, r, failure)
			return
		}
		writeJSON(w, http.StatusOK, current)
	case opPost, opUpdate:
		sent, failure := h.post(r.Context(), request)
		if failure != nil {
			h.fail(w, r, failure)
			return
		}
		writeJSON(w, http.StatusOK, sent)
	case opEnd:
		h.end(request, r.Header.Get(starterHeader))
		writeJSON(w, http.StatusAccepted, struct{}{})
	case opRestart:
		h.restart(w)
	case opSubscribe:
		if failure := h.subscribe(w, r.Context(), request); failure != nil {
			h.fail(w, r, failure)
		}
	}
}

// giveWay refuses the request of a client with a higher version than the hub's,
// and drains, so that the client starts a hub of its own version.
func (h *hub) giveWay(w http.ResponseWriter, r *http.Request, clientVersion string) {
	h.mu.Lock()
	h.draining = true
	err := raiseMinHubVersion(h.dir, clientVersion)
	h.mu.Unlock()
	if err != nil {
		h.log.Printf("recording the lowest hub version: %v", err)
	}
	h.fail(w, r, &wireError{codeProtocolMismatch, fmt.Sprintf("the client has version %s and the hub version %s, which exits", clientVersion, version)})
	if err := http.NewResponseController(w).Flush(); err != nil {
		h.log.Printf("answering a newer client: %v", err)
	}
	h.beginDrain("a client has version " + clientVersion)
}

// refuseOlder returns the refusal of a client whose version is too low. It has the
// refusal posted in the thread that the request names, if that thread is to get
// one.
func (h *hub) refuseOlder(w http.ResponseWriter, r *http.Request, clientVersion string) *wireError {
	refusal := &wireError{codeProtocolMismatch, h.olderClients.refusal(version, clientVersion)}
	body, failure := readBody(w, r)
	var request hubRequest
	if failure != nil || json.Unmarshal(body, &request) != nil ||
		request.Workspace == "" || request.Channel == "" || request.ThreadTS == "" || request.checkApproved() != nil {
		return refusal
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.draining && !h.suspended[request.thread()] {
		h.suspended[request.thread()] = true
		h.open++
		go h.postRefusal(&request, refusal.Message)
	}
	return refusal
}

// postRefusal posts text in the thread of a request whose version is not served,
// once the channel has passed its check. It outlasts temporary failures, and
// gives up on any other and when the hub drains. Its caller has counted it as an
// open request.
func (h *hub) postRefusal(request *hubRequest, text string) {
	defer h.leave()
	notice := messageContent{Channel: request.Channel, ThreadTS: request.ThreadTS, Text: text}
	pair, err := h.storedPair(request.Workspace)
	if err == nil {
		err = h.outlast(h.drained, request, "posting that a version is not served", func() error {
			current, err := h.slack.channelInfo(h.drained, pair.Bot, request.Channel)
			if err == nil {
				err = h.compare(request, current)
			}
			if err != nil {
				return err
			}
			if h.drained.Err() != nil {
				return errSendAgain
			}
			_, err = h.slack.sendMessage(context.Background(), pair.Bot, notice)
			return err
		})
	}
	var failure *wireError
	if errors.As(err, &failure) && failure.Code == codeChannelChanged {
		h.mu.Lock()
		delete(h.suspended, request.thread()) // A later request may find the channel approved.
		h.mu.Unlock()
	}
	if err != nil {
		h.log.Printf("workspace %q channel %q: dropped the notice that a version is not served: %q", request.Workspace, request.Channel, err.Error())
		return
	}
	h.log.Printf("workspace %q channel %q: posted the notice that a version is not served", request.Workspace, request.Channel)
}

// end drops the `final` of a thread's subscribers and has the request's text, if
// any, posted in the thread. It waits for neither Slack nor the client, whose
// starterHeader is starter.
func (h *hub) end(request *hubRequest, starter string) {
	h.dropFinals(request.thread())
	if request.Text == "" {
		return
	}
	h.enter()
	go func() {
		defer h.leave()
		if _, failure := h.post(h.drained, request); failure != nil {
			h.leaveWithStarter(starter, failure)
		}
	}()
}

// readHubRequest returns the request once its protocol, operation and
// arguments are right.
func readHubRequest(w http.ResponseWriter, r *http.Request) (*hubRequest, *wireError) {
	if r.Method != http.MethodPost || r.URL.Path != "/" {
		return nil, &wireError{codeBadRequest, fmt.Sprintf("the hub answers only POST /, not %s %s", r.Method, r.URL.Path)}
	}
	if clientVersion := r.Header.Get(protocolHeader); !versionPattern.MatchString(clientVersion) {
		return nil, &wireError{codeBadRequest, fmt.Sprintf("the header %s is %q, which is not a version", protocolHeader, clientVersion)}
	}
	body, failure := readBody(w, r)
	if failure != nil {
		return nil, failure
	}

	var request hubRequest
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, &wireError{codeBadRequest, "the body is not a JSON object with the arguments of an operation"}
	}
	required := map[string]string{"op": request.Op}
	switch request.Op {
	case "", opRestart:
	case opChannel:
		required["workspace"], required["channel"] = request.Workspace, request.Channel
	case opPost:
		required["workspace"], required["channel"], required["text"] = request.Workspace, request.Channel, request.Text
	case opUpdate:
		required["workspace"], required["channel"], required["text"] = request.Workspace, request.Channel, request.Text
		required["ts"] = request.TS
	case opEnd, opSubscribe:
		required["workspace"], required["channel"], required["thread_ts"] = request.Workspace, request.Channel, request.ThreadTS
	default:
		return nil, &wireError{codeUnknownOp, fmt.Sprintf("the hub has no operation %q", request.Op)}
	}
	for _, name := range []string{"op", "workspace", "channel", "text", "ts", "thread_ts"} {
		if value, needed := required[name]; needed && value == "" {
			return nil, &wireError{codeBadRequest, fmt.Sprintf("the argument %q is missing", name)}
		}
	}
	if request.Op != opRestart && request.Op != opChannel {
		if err := request.checkApproved(); err != nil {
			return nil, &wireError{codeBadRequest, err.Error()}
		}
	}
	return &request, nil
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, *wireError) {
	connection := http.NewResponseController(w)
	if err := connection.SetReadDeadline(time.Now().Add(bodyTimeout)); err != nil {
		return nil, &wireError{codeBadRequest, "the request could not be read: " + err.Error()}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return nil, &wireError{codeBadRequest, "the request could not be read: " + err.Error()}
	}
	// The request's context ends with a failed read, so a deadline left in
	// place would end a post that waits longer.
	if err := connection.SetReadDeadline(time.Time{}); err != nil {
		return nil, &wireError{codeBadRequest, "the request could not be read: " + err.Error()}
	}
	return body, nil
}

func (r *hubRequest) checkApproved() error {
	switch {
	case r.Approved == nil:
		return errors.New(`the argument "approved" is missing`)
	case r.Approved.Name == "":
		return errors.New(`the argument "approved" has no name`)
	case !visibilityPattern.MatchString(r.Approved.Visibility):
		return fmt.Errorf(`the argument "approved" has the visibility %q, which no channel has`, r.Approved.Visibility)
	}
	if _, err := r.Approved.oldestTS(); err != nil {
		return fmt.Errorf(`the argument "approved" has no usable time: %w`, err)
	}
	return nil
}

var errSendAgain = &wireError{codeSendAgain, "the hub is restarting and did not carry out the request; send it again"}

func (h *hub) fail(w http.ResponseWriter, r *http.Request, failure *wireError) {
	if failure.Code == codeProtocolMismatch {
		w.Header().Set("Upgrade", programName+"/"+version)
	}
	h.leaveWithStarter(r.Header.Get(starterHeader), failure)
	writeJSON(w, codeStatus[failure.Code], errorBody{failure})
}

// leaveWithStarter sets leaveWhenAlone when a request failed for a missing or
// refused pair and its starterHeader is that of the client that started the hub.
func (h *hub) leaveWithStarter(starter string, failure *wireError) {
	if h.starter == "" || starter != h.starter || failure.Code != codeNoTokens && failure.Code != codeTokensRefused {
		return
	}
	h.mu.Lock()
	h.leaveWhenAlone = true
	h.mu.Unlock()
}

// restart answers before the hub drains. It refuses new posts before it
// answers, so that none sent after the answer goes out with the old tokens.
func (h *hub) restart(w http.ResponseWriter) {
	h.mu.Lock()
	h.draining = true
	h.mu.Unlock()
	writeJSON(w, http.StatusOK, struct{}{})
	if err := http.NewResponseController(w).Flush(); err != nil {
		h.log.Printf("answering a restart: %v", err)
	}
	h.beginDrain("a restart was asked for")
}

// post posts or rewrites a message in its channel's turn, waiting as long as
// Slack's rate limit asks. It gives up when the client disconnects or the hub
// drains, except on a chat.postMessage or chat.update call that has already gone
// out.
func (h *hub) post(client context.Context, request *hubRequest) (*slackMessage, *wireError) {
	ctx, cancel := context.WithCancel(client)
	defer cancel()
	defer context.AfterFunc(h.drained, cancel)()

	endTurn, err := h.channels.take(ctx, request.Workspace+"/"+request.Channel)
	if err != nil {
		return nil, errSendAgain
	}
	defer endTurn()
	var posted *slackMessage
	err = h.waitOutLimits(ctx, request, func() error {
		posted, err = h.sendOnce(ctx, request)
		return err
	})
	return posted, h.describe(request, err)
}

// waitOutLimits repeats call, waiting as long as Slack asks, until it returns
// anything but a rate limit. When ctx ends during a wait it returns
// errSendAgain.
func (h *hub) waitOutLimits(ctx context.Context, request *hubRequest, call func() error) error {
	for {
		err := call()
		var limit *slackRateLimit
		if !errors.As(err, &limit) {
			return err
		}
		h.log.Printf("workspace %q channel %q: rate limited for %s", request.Workspace, request.Channel, limit.retryAfter)
		select {
		case <-time.After(limit.retryAfter):
		case <-ctx.Done():
			return errSendAgain
		}
	}
}

// content returns the message of a request that has one.
func (r *hubRequest) content() messageContent {
	content := messageContent{Channel: r.Channel, ThreadTS: r.ThreadTS, Text: r.Text, Blocks: r.Blocks}
	if r.Op == opUpdate {
		content.ThreadTS, content.TS = "", r.TS
	}
	return content
}

// sendOnce checks the channel and sends the message. When ctx has ended by the
// time of the check's result, it sends nothing and returns errSendAgain.
func (h *hub) sendOnce(ctx context.Context, request *hubRequest) (*slackMessage, error) {
	pair, err := h.checkedPair(ctx, request.Workspace)
	if err == nil {
		err = h.checkBeforePost(ctx, request, pair)
	}
	if ctx.Err() != nil {
		return nil, errSendAgain
	}
	if err != nil {
		return nil, err
	}
	// Ending this call early would leave unknown whether Slack took the post.
	sent, err := h.slack.sendMessage(context.WithoutCancel(ctx), pair.Bot, request.content())
	if err != nil {
		return nil, err
	}
	did := "posted"
	if request.Op == opUpdate {
		did = "rewrote"
	}
	h.log.Printf("workspace %q channel %q: %s %q", request.Workspace, sent.Channel, did, sent.TS)
	return &sent, nil
}

// checkBeforePost checks the channel. Any refusal is a slack-error, one about
// the token included, as it is for the post itself.
func (h *hub) checkBeforePost(ctx context.Context, request *hubRequest, pair tokenPair) error {
	current, err := h.slack.channelInfo(ctx, pair.Bot, request.Channel)
	var refusal *slackRefusal
	switch {
	case errors.As(err, &refusal):
		return &wireError{codeSlackError, refusedChannel(request, err)}
	case err != nil:
		return err
	}
	return h.compare(request, current)
}

// channel returns what a channel is now, waiting as long as Slack's rate limit
// asks.
func (h *hub) channel(client context.Context, request *hubRequest) (*channelRecord, *wireError) {
	ctx, cancel := context.WithCancel(client)
	defer cancel()
	defer context.AfterFunc(h.drained, cancel)()

	pair, err := h.storedPair(request.Workspace)
	if err != nil {
		return nil, h.describe(request, err)
	}
	var current channelRecord
	err = h.waitOutLimits(ctx, request, func() error {
		current, err = h.slack.channelInfo(ctx, pair.Bot, request.Channel)
		return err
	})
	switch {
	case ctx.Err() != nil:
		return nil, errSendAgain
	case err != nil:
		return nil, h.describe(request, refusedRead(request, err, refusedChannel(request, err)))
	case current.At == "":
		return nil, h.describe(request, errors.New("answer to conversations.info has no date"))
	}
	return &current, nil
}

func refusedChannel(request *hubRequest, err error) string {
	return fmt.Sprintf("Slack refused conversations.info for channel %s: %s", request.Channel, err)
}

// refusedRead turns the error of a call that reads with the bot token into the
// answer to a client when Slack refused the call: one about the token, or else
// a slack-error that says otherwise. It returns any other error as it is.
func refusedRead(request *hubRequest, err error, otherwise string) error {
	var refusal *slackRefusal
	switch {
	case !errors.As(err, &refusal):
		return err
	case refusal.refusesToken():
		return pairError(request.Workspace, &tokenFailure{"bot", err})
	}
	return &wireError{codeSlackError, otherwise}
}

// compare returns the failure for a channel that is not what the request's
// record says, and nil for one that is. On a difference it ends the channel's
// streams.
func (h *hub) compare(request *hubRequest, current channelRecord) error {
	if request.Approved.matches(current) {
		return nil
	}
	h.endStreams(request.Workspace, request.Channel, current)
	return request.Approved.changedError(request.Channel, current)
}

// describe turns the error of a request into the answer to its client. A refusal
// that is not yet a *wireError is a post's or an update's.
func (h *hub) describe(request *hubRequest, err error) *wireError {
	if err == nil {
		return nil
	}
	var known *wireError
	var refusal *slackRefusal
	switch {
	case errors.As(err, &known):
	case errors.As(err, &refusal):
		known = &wireError{codeSlackError, fmt.Sprintf("Slack refused %s for channel %s: %s", refusal.method, request.Channel, refusal.reason)}
	default:
		known = &wireError{codeSlackUnreachable, err.Error()}
	}
	h.log.Printf("workspace %q channel %q: %s: %q", request.Workspace, request.Channel, known.Code, known.Message)
	return known
}

func (h *hub) storedPair(workspace string) (tokenPair, error) {
	pair, stored := h.tokens[workspace]
	if !stored {
		return pair, &wireError{codeNoTokens, fmt.Sprintf("no tokens are stored for workspace %s", workspace)}
	}
	return pair, nil
}

// checkedPair returns a workspace's pair once Slack has accepted both tokens.
// It asks Slack again after every check that did not pass.
func (h *hub) checkedPair(ctx context.Context, workspace string) (tokenPair, error) {
	pair, err := h.storedPair(workspace)
	if err != nil {
		return pair, err
	}
	endTurn, err := h.checks.take(ctx, workspace)
	if err != nil {
		return pair, err
	}
	defer endTurn()
	if h.isChecked(workspace) {
		return pair, nil
	}
	_, err = h.checkPair(ctx, workspace, pair)
	return pair, pairError(workspace, err)
}

func (h *hub) isChecked(workspace string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.checked[workspace]
}

// checkPair has Slack check the pair, and returns the URL of a Socket Mode
// connection, which the check gives. It skips the bot token once Slack has
// accepted the pair. The caller has the workspace's turn in h.checks.
func (h *hub) checkPair(ctx context.Context, workspace string, pair tokenPair) (string, error) {
	checked := h.isChecked(workspace)
	if !checked {
		if _, err := h.slack.authTest(ctx, pair.Bot); err != nil {
			return "", &tokenFailure{"bot", err}
		}
	}
	address, err := h.slack.connectionsOpen(ctx, pair.App)
	if err != nil {
		return "", &tokenFailure{"app-level", err}
	}
	if !checked {
		h.mu.Lock()
		h.checked[workspace] = true
		h.mu.Unlock()
		h.log.Printf("workspace %q: Slack accepted the tokens", workspace)
	}
	return address, nil
}

// tokenFailure is the error of a Slack call, with the token of a pair it used.
type tokenFailure struct {
	token string
	err   error
}

func (f *tokenFailure) Error() string { return f.err.Error() }

func (f *tokenFailure) Unwrap() error { return f.err }

// pairError turns a *tokenFailure in which Slack refused the token into the
// answer to a client, and returns any other error as it is.
func pairError(workspace string, err error) error {
	var failure *tokenFailure
	var refusal *slackRefusal
	if !errors.As(err, &failure) || !errors.As(err, &refusal) {
		return err
	}
	return &wireError{codeTokensRefused, fmt.Sprintf("Slack refused the %s token of workspace %s: %s (%s)", failure.token, workspace, failure, refusal.method)}
}
