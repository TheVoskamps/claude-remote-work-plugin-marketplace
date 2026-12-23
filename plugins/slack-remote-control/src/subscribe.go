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

// streamItem is what a stream carries: a person's reply, or an interaction with
// a message of the thread.
type streamItem struct {
	reply       threadMessage
	envelopeID  string // of the interaction
	interaction []byte // its payload as JSON on one line; nil for a reply
}

// subscription collects the live items of one thread for one subscriber.
type subscription struct {
	workspace string
	channel   string
	threadTS  string
	approved  channelRecord
	stop      context.CancelFunc // ends the stream, or the wait for it
	arrived   chan struct{}      // has an item when items may be held

	final string // what to post when the subscriber disconnects, or empty; guarded by the hub's mu

	mu      sync.Mutex
	held    []streamItem
	open    bool           // the client has its 200 answer and the stream has not ended
	changed *channelRecord // what the channel had become when end was called
}

func newSubscription(request *hubRequest, stop context.CancelFunc) *subscription {
	sub := &subscription{
		workspace: request.Workspace, channel: request.Channel, threadTS: request.ThreadTS, approved: *request.Approved,
		stop: stop, arrived: make(chan struct{}, 1),
	}
	if request.Final != nil {
		sub.final = request.Final.Text
	}
	return sub
}

// hold adds an item without waiting for the stream, so that a slow client
// cannot hold up the Slack connection.
func (s *subscription) hold(item streamItem) {
	s.mu.Lock()
	s.held = append(s.held, item)
	s.mu.Unlock()
	select {
	case s.arrived <- struct{}{}:
	default:
	}
}

// first returns the oldest held item, if any, and keeps it.
func (s *subscription) first() (streamItem, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.held) == 0 {
		return streamItem{}, false
	}
	return s.held[0], true
}

// discardFirst removes the oldest held item.
func (s *subscription) discardFirst() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = s.held[1:]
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

// thread names a thread across workspaces.
type thread struct{ workspace, channel, ts string }

func (r *hubRequest) thread() thread { return thread{r.Workspace, r.Channel, r.ThreadTS} }

func (s *subscription) thread() thread { return thread{s.workspace, s.channel, s.threadTS} }

// register adds a subscription. A `final` that waits for one to its thread is
// then not posted.
func (h *hub) register(sub *subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subscriptions[sub] = true
	h.dropFinal(sub.thread())
}

// unregister removes a subscription. With gone set, its client disconnected: its
// `final` is then posted after finalWait. It is not posted when somebody else is
// subscribed to the thread or subscribes within that time, when an `end` for the
// thread arrives before it is due, when the channel has changed, or when the hub
// drains. The caller of unregister is an open request.
func (h *hub) unregister(sub *subscription, gone bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subscriptions, sub)
	if !gone || sub.final == "" || h.draining {
		return
	}
	for other := range h.subscriptions {
		if other.thread() == sub.thread() {
			return
		}
	}
	h.dropFinal(sub.thread())
	ctx, cancel := context.WithCancel(h.drained)
	waiting := &waitingFinal{cancel}
	h.finals[sub.thread()] = waiting
	h.open++
	go h.postFinal(ctx, waiting, &hubRequest{
		Op: opEnd, Workspace: sub.workspace, Channel: sub.channel, Approved: &sub.approved, ThreadTS: sub.threadTS, Text: sub.final,
	})
}

// waitingFinal is a `final` whose thread may still get another subscriber.
type waitingFinal struct{ cancel context.CancelFunc }

// dropFinal gives up the `final` that waits for a thread, if any. The caller
// holds h.mu.
func (h *hub) dropFinal(of thread) {
	if waiting := h.finals[of]; waiting != nil {
		delete(h.finals, of)
		waiting.cancel()
	}
}

// postFinal posts a `final` after finalWait, unless it is dropped or the hub
// drains before. Its caller has counted it as an open request.
func (h *hub) postFinal(ctx context.Context, waiting *waitingFinal, request *hubRequest) {
	defer h.leave()
	defer waiting.cancel()
	select {
	case <-time.After(finalWait):
	case <-ctx.Done():
		return
	}
	h.mu.Lock()
	due := h.finals[request.thread()] == waiting
	if due {
		delete(h.finals, request.thread())
	}
	h.mu.Unlock()
	if due {
		_, _ = h.post(h.drained, request) // It logs its failure.
	}
}

// dropFinals makes sure that no `final` is posted in a thread for its present
// and past subscribers.
func (h *hub) dropFinals(of thread) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropFinal(of)
	for sub := range h.subscriptions {
		if sub.thread() == of {
			sub.final = ""
		}
	}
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
		_, err := h.slack.sendMessage(context.Background(), h.tokens[workspace].Bot, messageContent{Channel: channel, ThreadTS: threadTS, Text: text})
		return err
	})
	if err != nil {
		h.log.Printf("workspace %q channel %q: dropped the notice that the channel changed: %q", workspace, channel, err.Error())
		return
	}
	h.log.Printf("workspace %q channel %q: posted the notice that the channel changed", workspace, channel)
}

// stream is the answer to one subscribe request.
type stream struct {
	w       http.ResponseWriter
	ended   context.Context // done once the stream has to end
	request *hubRequest
	pair    tokenPair
	sub     *subscription
	id      string
	oldest  string          // the time of the approval as a message time
	sent    map[string]bool // the replies sent, by their time

	release  func() bool // keeps the end of ended from reaching w; set once answered
	answered bool        // the client has its 200 answer
	broken   bool        // a write failed, so the client is gone
	lost     bool        // the client was told that the connection to Slack is lost
}

// subscribe streams what happens in a thread until the channel changes, Slack
// asks for a new connection, a check of the channel fails, the hub drains or the
// client leaves. It returns a failure only when it has not answered yet.
func (h *hub) subscribe(w http.ResponseWriter, client context.Context, request *hubRequest) *wireError {
	ctx, cancel := context.WithCancel(client)
	defer cancel()
	defer context.AfterFunc(h.drained, cancel)()

	sub := newSubscription(request, cancel)
	s := &stream{w: w, ended: ctx, request: request, sub: sub, id: rand.Text(), sent: map[string]bool{}}
	defer func() {
		if s.answered {
			s.release()
		}
	}()
	h.register(sub)
	err := h.feed(ctx, s)
	current := sub.finish()
	h.unregister(sub, current == nil && (client.Err() != nil || s.broken))
	switch {
	case s.answered && current != nil:
		// An error holds only text, which always encodes.
		data, _ := json.Marshal(sub.approved.changedError(sub.channel, *current))
		s.write("", eventChannelChanged, data)
		return nil
	case s.answered:
		return nil
	case current != nil:
		return h.describe(request, sub.approved.changedError(sub.channel, *current))
	case ctx.Err() != nil, h.drained.Err() != nil:
		return errSendAgain
	}
	return h.describe(request, err)
}

// feed feeds a stream over the workspace's Slack connections, one after the
// other. It returns when the stream has to end, with an error when that is a
// failure.
func (h *hub) feed(ctx context.Context, s *stream) error {
	var err error
	if s.pair, err = h.storedPair(s.request.Workspace); err != nil {
		return err
	}
	if s.oldest, err = s.request.Approved.oldestTS(); err != nil {
		return err
	}
	for {
		open, err := h.openSession(ctx, s.request.Workspace, s.pair)
		if err != nil {
			return err
		}
		if s.lost {
			s.lost = false
			s.write("", eventReestablished, []byte("{}"))
		}
		err = h.feedOver(ctx, open, s)
		// The stream goes on only when its connection dropped.
		// A hub that drains drops its connections itself, maybe before ctx ends.
		if err != nil || ctx.Err() != nil || h.drained.Err() != nil || s.broken || open.dropped.Err() == nil {
			return err
		}
		if !s.answered {
			continue
		}
		if open.toReconnect() {
			return nil
		}
		s.lost = true
		s.write("", eventLost, []byte("{}"))
	}
}

// feedOver feeds a stream over one Slack connection: the thread's history, and
// then what happens live. It answers the client first when that has no answer
// yet. Its error is that Slack refused a call or that the channel changed.
func (h *hub) feedOver(ctx context.Context, open *session, s *stream) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(open.dropped, cancel)()

	// Joining before the history is read leaves no gap between the two.
	open.join(s.sub)
	defer open.part(s.sub)
	history, err := h.threadReplies(ctx, s.request, s.pair)
	if err == nil {
		err = h.checkBeforeHistory(ctx, s.request, s.pair)
	}
	// A difference that this check finds ends ctx too.
	var failure *wireError
	if errors.As(err, &failure) {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	if !s.answered {
		if !s.sub.begin() {
			return nil
		}
		s.answer()
	}
	h.sendItems(ctx, s, history)
	return nil
}

func (s *stream) answer() {
	s.answered = true
	// A client that has stopped reading cannot hold up a drain.
	s.release = context.AfterFunc(s.ended, func() {
		_ = http.NewResponseController(s.w).SetWriteDeadline(time.Now().Add(flushTimeout))
	})
	s.w.Header().Set("Content-Type", "text/event-stream")
	// The write deadline would also bind a next request on this connection.
	s.w.Header().Set("Connection", "close")
	s.w.WriteHeader(http.StatusOK)
	s.flush()
}

func (s *stream) flush() {
	if err := http.NewResponseController(s.w).Flush(); err != nil {
		s.broken = true
	}
}

// write sends one event, without an id when that is empty.
func (s *stream) write(id, event string, data []byte) {
	if id != "" {
		id = "id: " + s.id + ":" + id + "\n"
	}
	if _, err := fmt.Fprintf(s.w, "%sevent: %s\ndata: %s\n\n", id, event, data); err != nil {
		s.broken = true
		return
	}
	s.flush()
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
func (h *hub) threadReplies(ctx context.Context, request *hubRequest, pair tokenPair) ([]streamItem, error) {
	var replies []streamItem
	for cursor := ""; ; {
		var page []threadMessage
		var next string
		err := h.outlast(ctx, request, "reading a thread", func() (err error) {
			page, next, err = h.slack.threadPage(ctx, pair.Bot, request.Channel, request.ThreadTS, cursor)
			return err
		})
		if err != nil {
			return nil, refusedRead(request, err, fmt.Sprintf("Slack refused conversations.replies for the thread in channel %s: %s", request.Channel, err))
		}
		for _, message := range page {
			if message.isPersonsReply(request.ThreadTS) {
				replies = append(replies, streamItem{reply: message})
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	slices.SortStableFunc(replies, func(a, b streamItem) int { return compareTS(a.reply.TS, b.reply.TS) })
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

// sendItems sends the history and then what the subscription collects. It checks
// the channel before each item that the subscription collects; the caller has
// checked it for the history. It returns once ctx has ended, a check has failed
// or the client is gone. A client that sees the stream end gets the replies it
// lacks by subscribing again, except after the event that the channel changed.
func (h *hub) sendItems(ctx context.Context, s *stream, history []streamItem) {
	for _, item := range history {
		if ctx.Err() != nil || s.broken {
			return
		}
		if s.wants(item) {
			s.send(item)
		}
	}
	for !s.broken {
		item, exists := s.sub.first()
		if !exists {
			select {
			case <-s.sub.arrived:
				continue
			case <-ctx.Done():
				return
			}
		}
		if s.wants(item) {
			// An item stays held until it is sent, for the next connection.
			if !h.mayDeliver(ctx, s.request, s.pair) {
				return
			}
			s.send(item)
		}
		s.sub.discardFirst()
	}
}

// wants reports whether an item belongs in the stream: every interaction, and
// each reply once that is newer than the request's After and no older than the
// approval.
func (s *stream) wants(item streamItem) bool {
	if item.interaction != nil {
		return true
	}
	ts := item.reply.TS
	return !s.sent[ts] && compareTS(ts, s.oldest) >= 0 && (s.request.After == "" || compareTS(ts, s.request.After) > 0)
}

func (s *stream) send(item streamItem) {
	if item.interaction != nil {
		s.write(item.envelopeID, eventInteractive, item.interaction)
		return
	}
	s.sent[item.reply.TS] = true
	s.write(item.reply.TS, eventMessage, item.reply.line)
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
