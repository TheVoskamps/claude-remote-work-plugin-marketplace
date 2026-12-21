package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"
)

// subscription collects the live replies of one thread for one stream.
type subscription struct {
	workspace string
	channel   string
	threadTS  string
	approved  channelRecord
	stop      context.CancelFunc // ends the stream, or the wait for it
	arrived   chan struct{}      // has an item when replies may be held

	mu      sync.Mutex
	held    []threadMessage
	open    bool           // the client has its 200 answer and the stream has not ended
	changed *channelRecord // what the channel had become when end was called
}

func newSubscription(request *hubRequest, stop context.CancelFunc) *subscription {
	return &subscription{
		workspace: request.Workspace, channel: request.Channel, threadTS: request.ThreadTS, approved: *request.Approved,
		stop: stop, arrived: make(chan struct{}, 1),
	}
}

// hold adds a reply without waiting for the stream, so that a slow client
// cannot hold up the Slack connection.
func (s *subscription) hold(reply threadMessage) {
	s.mu.Lock()
	s.held = append(s.held, reply)
	s.mu.Unlock()
	select {
	case s.arrived <- struct{}{}:
	default:
	}
}

// take removes and returns the held replies.
func (s *subscription) take() []threadMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.held
	s.held = nil
	return held
}

// begin marks the stream as open. It returns false when end was called before.
func (s *subscription) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open = s.changed == nil
	return s.open
}

// end stops the subscription because its channel became current. It reports
// whether that ended an open stream.
func (s *subscription) end(current channelRecord) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed != nil {
		return false
	}
	s.changed = &current
	s.stop()
	return s.open
}

// finish marks the stream as ended and returns what the channel had become when
// that is why it ended, or else nil.
func (s *subscription) finish() *channelRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open = false
	return s.changed
}

func (h *hub) register(sub *subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subscriptions[sub] = true
}

func (h *hub) unregister(sub *subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subscriptions, sub)
}

// endStreams ends every stream on a channel whose approved record is not what
// the channel is now, and posts one notice in each of their threads. Its caller
// is an open request.
func (h *hub) endStreams(workspace, channel string, current channelRecord) {
	// Threads by their time, each with its newest record.
	ended := map[string]channelRecord{}
	h.mu.Lock()
	for sub := range h.subscriptions {
		if sub.workspace != workspace || sub.channel != channel || sub.approved.matches(current) || !sub.end(current) {
			continue
		}
		if other, exists := ended[sub.threadTS]; !exists || other.olderThan(sub.approved) {
			ended[sub.threadTS] = sub.approved
		}
	}
	h.mu.Unlock()
	if len(ended) > 0 {
		h.log.Printf("workspace %q channel %q: the channel changed, which ended the streams of %d threads", workspace, channel, len(ended))
	}
	for threadTS, approved := range ended {
		h.enter()
		go h.postNotice(workspace, channel, threadTS, approved.pausedNotice(current))
	}
}

// postNotice posts a notice in a thread without checking the channel. It waits
// as long as Slack's rate limit asks, and gives up on any other failure and
// when the hub drains. Its caller has called h.enter for it.
func (h *hub) postNotice(workspace, channel, threadTS, text string) {
	defer h.leave()
	request := &hubRequest{Workspace: workspace, Channel: channel}
	err := h.waitOutLimits(h.drained, request, func() error {
		if h.drained.Err() != nil {
			return errSendAgain
		}
		_, err := h.slack.postMessage(context.Background(), h.tokens[workspace].Bot, channel, threadTS, text)
		return err
	})
	if err != nil {
		h.log.Printf("workspace %q channel %q: dropped the notice that the channel changed: %q", workspace, channel, err.Error())
		return
	}
	h.log.Printf("workspace %q channel %q: posted the notice that the channel changed", workspace, channel)
}

// subscribe streams a thread's replies until the channel changes, the Slack
// connection drops, a check of the channel fails, the hub drains or the client
// leaves. It returns a failure only when it has not answered yet.
func (h *hub) subscribe(w http.ResponseWriter, client context.Context, request *hubRequest) *wireError {
	ctx, cancel := context.WithCancel(client)
	defer cancel()
	defer context.AfterFunc(h.drained, cancel)()

	pair, err := h.storedPair(request.Workspace)
	if err != nil {
		return h.describe(request, err)
	}
	for {
		answered, err := h.subscribeOnce(ctx, w, request, pair)
		switch {
		case answered:
			return nil
		case ctx.Err() != nil:
			return errSendAgain
		case err != nil:
			return h.describe(request, err)
		}
	}
}

// subscribeOnce subscribes over the workspace's current or next Slack
// connection. It returns false and no error when that connection drops, or
// another request finds that the channel changed, before the answer.
func (h *hub) subscribeOnce(ctx context.Context, w http.ResponseWriter, request *hubRequest, pair tokenPair) (answered bool, err error) {
	open, err := h.openSession(ctx, request.Workspace, pair)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(open.dropped, cancel)()

	sub := newSubscription(request, cancel)
	h.register(sub)
	defer h.unregister(sub)
	// Joining before the history is read leaves no gap between the two.
	open.join(sub)
	defer open.part(sub)
	history, err := h.threadReplies(ctx, request, pair)
	if err == nil {
		err = h.checkBeforeHistory(ctx, request, pair)
	}
	// A difference that this check finds ends ctx too.
	var failure *wireError
	if errors.As(err, &failure) {
		return false, err
	}
	if ctx.Err() != nil || !sub.begin() {
		return false, nil
	}
	h.stream(ctx, w, request, pair, history, sub)
	return true, nil
}

// checkBeforeHistory checks the channel. It outlasts temporary failures.
func (h *hub) checkBeforeHistory(ctx context.Context, request *hubRequest, pair tokenPair) error {
	var current channelRecord
	err := h.outlast(ctx, request, "checking the channel", func() (err error) {
		current, err = h.slack.channelInfo(ctx, pair.Bot, request.Channel)
		return err
	})
	if err != nil {
		return refusedRead(request, err, refusedChannel(request, err))
	}
	return h.compare(request, current)
}

// threadReplies returns every reply people made in a thread, oldest first. It
// outlasts temporary failures.
func (h *hub) threadReplies(ctx context.Context, request *hubRequest, pair tokenPair) ([]threadMessage, error) {
	var replies []threadMessage
	for cursor := ""; ; {
		var page []threadMessage
		var next string
		err := h.outlast(ctx, request, "reading a thread", func() (err error) {
			page, next, err = h.slack.threadPage(ctx, pair.Bot, request.Channel, request.ThreadTS, cursor)
			return err
		})
		if err != nil {
			return nil, refusedRead(request, err, fmt.Sprintf("Slack refused to read the thread in channel %s: %s", request.Channel, err))
		}
		for _, message := range page {
			if message.isPersonsReply(request.ThreadTS) {
				replies = append(replies, message)
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	slices.SortStableFunc(replies, func(a, b threadMessage) int { return compareTS(a.TS, b.TS) })
	return replies, nil
}

// outlast repeats call until it succeeds or its failure is not temporary. When
// ctx ends during a wait it returns ctx's error.
func (h *hub) outlast(ctx context.Context, request *hubRequest, doing string, call func() error) error {
	var retry backoff
	for {
		err := call()
		if err == nil || !temporary(err) {
			return err
		}
		h.log.Printf("workspace %q channel %q: %s failed: %q", request.Workspace, request.Channel, doing, err.Error())
		if err := retry.pause(ctx, err); err != nil {
			return err
		}
	}
}

// stream answers with the history and then what sub collects, each reply newer
// than request.After and no older than the approval as one event and none
// twice. It checks the channel before each reply that sub collects; the caller
// has checked it for the history. It returns once ctx has ended, a check has
// failed or the client is gone. A client that sees the stream end gets the
// replies it lacks by subscribing again, except after the event that the
// channel changed.
func (h *hub) stream(ctx context.Context, w http.ResponseWriter, request *hubRequest, pair tokenPair, history []threadMessage, sub *subscription) {
	connection := http.NewResponseController(w)
	// A client that has stopped reading cannot hold up a drain.
	defer context.AfterFunc(ctx, func() { _ = connection.SetWriteDeadline(time.Now().Add(flushTimeout)) })()
	w.Header().Set("Content-Type", "text/event-stream")
	// The write deadline would also bind a next request on this connection.
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)

	h.sendReplies(ctx, w, request, pair, history, sub)
	if current := sub.finish(); current != nil {
		// An error holds only text, which always encodes.
		data, _ := json.Marshal(sub.approved.changedError(sub.channel, *current))
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventChannelChanged, data)
		_ = connection.Flush() // A failure means that the client is gone.
	}
}

func (h *hub) sendReplies(ctx context.Context, w http.ResponseWriter, request *hubRequest, pair tokenPair, history []threadMessage, sub *subscription) {
	connection := http.NewResponseController(w)
	oldest, err := request.Approved.oldestTS()
	if err != nil {
		return
	}
	id := rand.Text()
	sent := map[string]bool{}
	wanted := func(reply threadMessage) bool {
		return !sent[reply.TS] && compareTS(reply.TS, oldest) >= 0 && (request.After == "" || compareTS(reply.TS, request.After) > 0)
	}
	send := func(reply threadMessage) bool {
		sent[reply.TS] = true
		_, err := fmt.Fprintf(w, "id: %s:%s\nevent: %s\ndata: %s\n\n", id, reply.TS, eventMessage, reply.line)
		return err == nil
	}
	for _, reply := range history {
		if ctx.Err() != nil || wanted(reply) && !send(reply) {
			return
		}
	}
	for {
		if err := connection.Flush(); err != nil {
			return
		}
		select {
		case <-sub.arrived:
		case <-ctx.Done():
			return
		}
		for _, reply := range sub.take() {
			if !wanted(reply) {
				continue
			}
			if !h.mayDeliver(ctx, request, pair) || !send(reply) {
				return
			}
			// The next reply's check can take long.
			if err := connection.Flush(); err != nil {
				return
			}
		}
	}
}

// mayDeliver checks the channel, waiting as long as Slack's rate limit asks. On
// any other failure, and when ctx has ended, it returns false.
func (h *hub) mayDeliver(ctx context.Context, request *hubRequest, pair tokenPair) bool {
	var current channelRecord
	err := h.waitOutLimits(ctx, request, func() (err error) {
		current, err = h.slack.channelInfo(ctx, pair.Bot, request.Channel)
		return err
	})
	if err == nil {
		err = h.compare(request, current)
	}
	if ctx.Err() == nil && err != nil {
		h.log.Printf("workspace %q channel %q: ended a stream, since checking the channel failed: %q", request.Workspace, request.Channel, err.Error())
	}
	return ctx.Err() == nil && err == nil
}
