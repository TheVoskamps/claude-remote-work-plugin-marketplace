package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	// errNoHub means that nothing listens on the socket.
	errNoHub = errors.New("no hub is running")
	// errNotTaken means that a hub went away before it took the request.
	errNotTaken = errors.New("the hub went away before it took the request")
	// errNoAnswer means that a hub went away after it took the request.
	errNoAnswer = errors.New("the hub went away before it answered, so the request may or may not have been carried out")
	// errStreamEnded means that a stream ended before the awaited event.
	errStreamEnded = errors.New("the hub ended the stream")
)

// versionRefusal is the hub's refusal of a client for its version.
type versionRefusal struct {
	*wireError
	hub string // the hub's version, or empty when the hub did not say
}

func (r *versionRefusal) Unwrap() error { return r.wireError }

// isOutdated reports whether the hub has a lower version than this client. It
// then makes way for a hub of this client's version.
func (r *versionRefusal) isOutdated() bool { return r.hub != "" && compareVersions(r.hub, version) < 0 }

// hubClient sends requests to the hub on the state directory's socket.
type hubClient struct {
	dir     string
	starter string // tells a hub this client started that it did
	http    *http.Client

	// refused is set once a hub that does not make way refused this client for its
	// version. The client then sends nothing more.
	refused atomic.Pointer[versionRefusal]
}

func newHubClient(dir string) *hubClient {
	socket := filepath.Join(dir, socketFileName)
	return &hubClient{
		dir:     dir,
		starter: rand.Text(),
		http: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, "unix", socket)
			},
			DisableKeepAlives: true,
			// The body waits until the hub asks for it. It is never sent
			// unasked, because hubWait ends the request first.
			ExpectContinueTimeout: 2 * hubWait,
		}},
	}
}

// about returns a request about the thread threadTS in a route's channel, or
// about the channel when threadTS is empty.
func about(to route, op, threadTS, text string) hubRequest {
	return hubRequest{Op: op, Workspace: to.workspace, Channel: to.channel, Approved: &to.record, ThreadTS: threadTS, Text: text}
}

// message carries out a request to post, rewrite or end, starting a hub when
// there is none.
func (c *hubClient) message(ctx context.Context, request hubRequest) (slackMessage, error) {
	var sent slackMessage
	err := c.persist(ctx, request, decodeInto(&sent), isSendAgain)
	return sent, err
}

// channel returns what a route's channel is now, starting a hub when there is
// none.
func (c *hubClient) channel(of route) (channelRecord, error) {
	var current channelRecord
	request := hubRequest{Op: opChannel, Workspace: of.workspace, Channel: of.channel}
	err := c.persist(context.Background(), request, decodeInto(&current), func(err error) bool {
		return isSendAgain(err) || errors.Is(err, errNoAnswer)
	})
	return current, err
}

// firstReply waits for the first reply a person makes in a thread and returns
// its text. It subscribes again each time its stream ends before that, unless
// the stream says that the channel changed.
func (c *hubClient) firstReply(to route, threadTS string) (string, error) {
	var text string
	request := about(to, opSubscribe, threadTS, "")
	read := func(body io.Reader) error {
		var reply struct {
			Text string `json:"text"`
		}
		if err := readReply(body, &reply); err != nil {
			return err
		}
		text = reply.Text
		return nil
	}
	err := c.persist(context.Background(), request, read, func(err error) bool {
		return isSendAgain(err) || errors.Is(err, errNoAnswer) || errors.Is(err, errStreamEnded)
	})
	return text, err
}

// follow carries out a subscribe request, starting a hub when there is none. It
// calls opened once the hub streams, and then handle with every event but the one
// that the channel changed, which it returns as its error. It does not subscribe
// again after the stream has ended.
func (c *hubClient) follow(ctx context.Context, request hubRequest, opened func(), handle func(hubEvent)) error {
	read := func(body io.Reader) error {
		opened()
		lines := bufio.NewReader(body)
		for {
			event, err := readEvent(lines)
			if err != nil {
				return err
			}
			handle(event)
		}
	}
	return c.persist(ctx, request, read, isSendAgain)
}

func isSendAgain(err error) bool {
	var failure *wireError
	return errors.As(err, &failure) && failure.Code == codeSendAgain
}

// persist sends a request, starting a hub when there is none. It sends the request
// again when no hub took it, when a hub of a lower version refused it, and after
// an error for which again returns true. It gives up on any other error, when ctx
// ends and when no hub takes the request in time.
func (c *hubClient) persist(ctx context.Context, request hubRequest, read func(io.Reader) error, again func(error) bool) error {
	deadline := time.Now().Add(hubWait)
	for {
		err := c.send(ctx, request, deadline, read)
		var refusal *versionRefusal
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &refusal) && refusal.isOutdated():
			if pauseForHub(deadline) != nil {
				return err
			}
			continue
		case errors.Is(err, errNoHub):
			started, err := c.startHub(deadline)
			if err != nil {
				return err
			}
			if started {
				continue
			}
		case errors.Is(err, errNotTaken):
		case again(err):
			// The hub may have held the request for any length of time, so the
			// wait for the next hub starts here.
			deadline = time.Now().Add(hubWait)
		default:
			return err
		}
		if err := pauseForHub(deadline); err != nil {
			return err
		}
	}
}

// restart asks a running hub to make way for one that reads the tokens file
// again. With no hub running it does nothing.
func (c *hubClient) restart() error {
	deadline := time.Now().Add(hubWait)
	for {
		err := c.send(context.Background(), hubRequest{Op: opRestart}, deadline, decodeInto(&struct{}{}))
		var refusal *versionRefusal
		outdated := errors.As(err, &refusal) && refusal.isOutdated()
		switch {
		case errors.Is(err, errNoHub):
			return nil
		case isSendAgain(err):
			return nil // The hub is already draining.
		case !outdated && !errors.Is(err, errNotTaken):
			return err
		}
		if late := pauseForHub(deadline); late != nil {
			if outdated {
				return err
			}
			return late
		}
	}
}

func pauseForHub(deadline time.Time) error {
	if time.Until(deadline) <= hubRetryPause {
		return errHubWait()
	}
	time.Sleep(hubRetryPause)
	return nil
}

func errHubWait() error {
	return fmt.Errorf("no hub took the request within %s", hubWait)
}

// send makes one request and calls read with the body of a successful answer. A
// hub must take the request before deadline; its answer may take any time, until
// ctx ends. After errNoHub and errNotTaken no hub has taken the request, and
// another try can succeed. The error wraps errNoAnswer when a hub took the request
// and no whole answer came, and a *wireError when the hub refused the request or
// has refused this client before. An error of read is returned as it is.
func (c *hubClient) send(ctx context.Context, request hubRequest, deadline time.Time, read func(io.Reader) error) error {
	if refused := c.refused.Load(); refused != nil {
		return refused
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tooLate := time.AfterFunc(time.Until(deadline), cancel)
	defer tooLate.Stop()
	// The hub asks for the body when it takes the request. Without that, the
	// request can be sent again and no post is made twice.
	var taken atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got100Continue: func() {
		taken.Store(true)
		tooLate.Stop()
	}})
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://hub/", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Expect", "100-continue")
	httpRequest.Header.Set(protocolHeader, version)
	httpRequest.Header.Set(starterHeader, c.starter)

	response, err := c.http.Do(httpRequest)
	if err == nil {
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode == http.StatusOK || response.StatusCode == http.StatusAccepted {
			return read(response.Body)
		}
		var body []byte
		if body, err = io.ReadAll(response.Body); err == nil {
			return c.readFailure(response, body)
		}
	}
	var dial *net.OpError
	switch {
	case taken.Load():
		return fmt.Errorf("%w: %w", errNoAnswer, err)
	case ctx.Err() != nil:
		return errHubWait()
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return errNoHub
	// On Linux, EAGAIN means that the socket's queue of connections is full, so
	// a later try can succeed.
	case errors.As(err, &dial) && dial.Op == "dial" && !errors.Is(err, syscall.EAGAIN):
		return fmt.Errorf("connecting to the hub: %w", err)
	}
	return errNotTaken
}

// decodeInto returns a reader for send that decodes a JSON answer into result.
func decodeInto(result any) func(io.Reader) error {
	return func(body io.Reader) error {
		data, err := io.ReadAll(body)
		if err != nil {
			return fmt.Errorf("%w: %w", errNoAnswer, err)
		}
		if err := json.Unmarshal(data, result); err != nil {
			return fmt.Errorf("reading the hub's answer: %w", err)
		}
		return nil
	}
}

// readReply decodes the data of a stream's next message event into result. Its
// error is a *wireError when the stream says that the channel changed, and
// errStreamEnded when the stream ends before either event is complete. It skips
// events of other names. It may read past the event, so a stream gives up only
// one reply this way.
func readReply(stream io.Reader, result any) error {
	lines := bufio.NewReader(stream)
	for {
		event, err := readEvent(lines)
		if err != nil {
			return err
		}
		if event.name != eventMessage {
			continue
		}
		if err := json.Unmarshal(event.data, result); err != nil {
			return fmt.Errorf("reading an event from the hub: %w", err)
		}
		return nil
	}
}

// hubEvent is one event of a stream.
type hubEvent struct {
	name string
	data []byte // JSON
}

// readEvent returns a stream's next event. Its error is a *wireError when that
// event says that the channel changed, and errStreamEnded when the stream ends
// before the event is complete.
func readEvent(lines *bufio.Reader) (hubEvent, error) {
	var event hubEvent
	for {
		line, err := lines.ReadString('\n')
		if err != nil {
			return event, errStreamEnded
		}
		if value, found := strings.CutPrefix(line, "event: "); found {
			event.name = strings.TrimSuffix(value, "\n")
		} else if value, found := strings.CutPrefix(line, "data: "); found {
			event.data = []byte(value)
		}
		if line != "\n" {
			continue
		}
		if event.name != eventChannelChanged {
			return event, nil
		}
		var changed wireError
		if err := json.Unmarshal(event.data, &changed); err != nil {
			return event, fmt.Errorf("reading an event from the hub: %w", err)
		}
		return event, &changed
	}
}

// readFailure returns the failure that the hub answered with. It sets c.refused on
// a refusal for the client's version by a hub that does not make way.
func (c *hubClient) readFailure(response *http.Response, body []byte) error {
	var failed errorBody
	if err := json.Unmarshal(body, &failed); err != nil || failed.Error == nil {
		return fmt.Errorf("the hub answered with status %s and no error it names", response.Status)
	}
	if failed.Error.Code != codeProtocolMismatch {
		return failed.Error
	}
	refusal := &versionRefusal{failed.Error, strings.TrimPrefix(response.Header.Get("Upgrade"), programName+"/")}
	if !refusal.isOutdated() {
		c.refused.Store(refusal)
	}
	return refusal
}

// startHub starts this program as a hub that outlives it. It reports whether
// the hub is ready; false without an error means that another hub holds the
// lock or that one of a higher version has to run.
func (c *hubClient) startHub(deadline time.Time) (ready bool, err error) {
	executable, err := os.Executable()
	if err != nil {
		return false, fmt.Errorf("finding this program: %w", err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return false, fmt.Errorf("starting a hub: %w", err)
	}
	defer func() { _ = reader.Close() }()
	started := exec.Command(executable, hubSubcommand) //nolint:gosec // G204: the program is this one.
	started.Dir = c.dir
	started.Env = append(os.Environ(), starterEnv+"="+c.starter)
	started.Stdout = writer
	started.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = started.Start()
	_ = writer.Close()
	if err != nil {
		return false, fmt.Errorf("starting a hub: %w", err)
	}

	if err := reader.SetReadDeadline(deadline); err != nil {
		return false, fmt.Errorf("starting a hub: %w", err)
	}
	report, err := bufio.NewReader(reader).ReadString('\n')
	report = strings.TrimSpace(report)
	if report == hubReady {
		// A session server can outlive the hub, which would stay a zombie.
		go func() { _ = started.Wait() }()
		return true, nil
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		_ = started.Process.Kill()
		_ = started.Wait()
		return false, errHubWait()
	}
	exit := started.Wait()
	switch {
	case report != "":
		return false, errors.New(report)
	case exit != nil:
		return false, fmt.Errorf("the hub failed before it was ready: %w", exit)
	}
	return false, nil
}
