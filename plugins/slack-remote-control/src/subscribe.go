package main

import (
	"bytes"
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

// readGrace is how long after a click was sent its client can have left without
// having read it.
const readGrace = time.Second

type sentClick struct {
	item streamItem
	at   time.Time
}

// subscription collects the live items of one thread for one subscriber.
type subscription struct {
	workspace string
	channel   string
	threadTS  string
	approved  channelRecord
	stop      context.CancelFunc // ends the stream, or the wait for it
	arrived   chan struct{}      // gets an item with each held one, unless it has one

	final string // what to post when the subscriber disconnects, or empty; guarded by the hub's mu

	mu      sync.Mutex
	held    []streamItem
	sent    []sentClick     // the last interactions sent
	clicks  map[string]bool // the envelope IDs of the interactions that hold was given
	open    bool            // the client has its 200 answer and the stream has not ended
	changed *channelRecord  // what the channel had become when end was called
}

func newSubscription(request *hubRequest, stop context.CancelFunc) *subscription {
	sub := &subscription{
		workspace: request.Workspace, channel: request.Channel, threadTS: request.ThreadTS, approved: *request.Approved,
		stop: stop, arrived: make(chan struct{}, 1), clicks: map[string]bool{},
	}
	if request.Final != nil {
		sub.final = request.Final.Text
	}
	return sub
}

// hold adds an item without waiting for the stream, so that a slow client
// cannot hold up the Slack connection. It ignores an interaction it had before.
func (s *subscription) hold(item streamItem) {
	s.mu.Lock()
	if item.interaction == nil || !s.clicks[item.envelopeID] {
		s.held = append(s.held, item)
	}
	if item.interaction != nil {
		s.clicks[item.envelopeID] = true
	}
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

// discardFirst removes the oldest held item, which is sent or not wanted.
func (s *subscription) discardFirst() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[0].interaction != nil {
		s.sent = slices.DeleteFunc(s.sent, func(click sentClick) bool { return time.Since(click.at) >= readGrace })
		s.sent = append(s.sent, sentClick{s.held[0], time.Now()})
	}
	s.held = s.held[1:]
}

// unreadClicks returns the interactions that the client may not have: those not
// sent, and, when it left, those sent so shortly before that it can have left them
// unread. A client passes over a click that it had before.
func (s *subscription) unreadClicks(left bool) []streamItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	var unread []streamItem
	for _, click := range s.sent {
		if left && time.Since(click.at) < readGrace {
			unread = append(unread, click.item)
		}
	}
	for _, item := range s.held {
		if item.interaction != nil {
			unread = append(unread, item)
		}
	}
	return unread
}

// holdsClick reports whether an interaction is still to be sent.
func (s *subscription) holdsClick() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.held, func(item streamItem) bool { return item.interaction != nil })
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

// isStopped reports whether end was called.
func (s *subscription) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed != nil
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
// then not posted, and the clicks kept with it go to the subscription.
func (h *hub) register(sub *subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subscriptions[sub] = true
	for _, click := range h.dropFinal(sub.thread()) {
		sub.hold(click)
	}
}

// unregister removes a stream's subscription and returns what the channel had become
// when that is why the stream ended, or else nil. It does nothing and returns false
// when endSubscription has first to send clicks. Unless the channel changed, the
// subscription has no `final` or the hub drains, the thread's other subscribers get
// the clicks its client may not have, or waitForReturn waits for one. The caller of
// unregister is an open request.
func (h *hub) unregister(client context.Context, s *stream) (current *channelRecord, done bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sub := s.sub
	left := client.Err() != nil || s.broken
	// No click arrives while h.mu is held. A draining hub can get one until its Slack
	// connection closes, which sendLastClicks waits for, and keeps none.
	if !left && !s.refused && !s.lastSent && !sub.isStopped() && (h.draining || sub.holdsClick()) {
		return nil, false
	}
	current = sub.finish()
	delete(h.subscriptions, sub)
	if current != nil || sub.final == "" || h.draining {
		return current, true
	}
	clicks := sub.unreadClicks(left)
	alone := true
	for other := range h.subscriptions {
		if other.thread() == sub.thread() {
			alone = false
			for _, click := range clicks {
				other.hold(click)
			}
		}
	}
	if !alone {
		return nil, true
	}
	request := &hubRequest{Op: opEnd, Workspace: sub.workspace, Channel: sub.channel, Approved: &sub.approved, ThreadTS: sub.threadTS}
	wait := returnWait
	if left {
		request.Text, wait = sub.final, finalWait
	}
	ctx, cancel := context.WithCancel(h.drained)
	waiting := &waitingFinal{cancel, clicks}
	h.finals[sub.thread()] = waiting
	h.open++
	go h.waitForReturn(ctx, waiting, wait, request)
	return nil, true
}

// waitingFinal is a thread without a subscriber that may still get another one.
type waitingFinal struct {
	cancel context.CancelFunc
	clicks []streamItem // for the next subscriber; guarded by the hub's mu
}

// dropFinal ends the wait for a thread's next subscriber, if any, and returns the
// clicks kept for it. The caller holds h.mu.
func (h *hub) dropFinal(of thread) []streamItem {
	waiting := h.finals[of]
	if waiting == nil {
		return nil
	}
	delete(h.finals, of)
	waiting.cancel()
	return waiting.clicks
}

// waitForReturn waits for a thread's next subscriber. When there is none in time,
// it tries to post the request's text, the `final`, if that is not empty. It gives
// up when the wait is dropped or the hub drains. Its caller has counted it as an
// open request.
func (h *hub) waitForReturn(ctx context.Context, waiting *waitingFinal, wait time.Duration, request *hubRequest) {
	defer h.leave()
	defer waiting.cancel()
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return
	}
	h.mu.Lock()
	due := h.finals[request.thread()] == waiting
	if due {
		delete(h.finals, request.thread())
	}
	h.mu.Unlock()
	if due && request.Text != "" {
		_, _ = h.post(h.drained, request) // Nobody waits for the outcome.
	}
}

// deliverInteraction hands the payload of an `interactive` envelope to every
// subscription to the thread of the message it is about, or keeps it for the next
// one while the hub waits for that. A subscription gets it whether or not its stream
// is on a Slack connection now, since no history brings it later.
func (h *hub) deliverInteraction(workspace, envelopeID string, payload json.RawMessage) error {
	var about struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
		Message struct {
			ThreadTS string `json:"thread_ts"`
		} `json:"message"`
	}
	if err := json.Unmarshal(payload, &about); err != nil {
		return err
	}
	var line bytes.Buffer
	if err := json.Compact(&line, payload); err != nil {
		return err
	}
	of := thread{workspace, about.Channel.ID, about.Message.ThreadTS}
	click := streamItem{envelopeID: envelopeID, interaction: line.Bytes()}
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subscriptions {
		if sub.thread() == of {
			sub.hold(click)
		}
	}
	if waiting := h.finals[of]; waiting != nil {
		waiting.clicks = append(waiting.clicks, click)
	}
	return nil
}

// dropFinals drops the `final` that waits for a thread, if any, with the clicks kept
// for the next subscriber, and the `final` of each present one.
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
	ended   context.Context // the stream has to end once this is done
	request *hubRequest
	pair    tokenPair
	sub     *subscription
	id      string
	oldest  string          // the time of the approval as a message time
	sent    map[string]bool // the replies sent, by their time

	release  func() bool // keeps the end of ended from reaching w; set once answered
	answered bool        // answer was called
	broken   bool        // a write failed
	refused  bool        // a call that the stream needs failed for good
	lost     bool        // eventLost was written, and eventReestablished not since
	lastSent bool        // sendLastClicks was called
}

// subscribe streams what happens in a thread until the stream has to end. It
// returns a failure only when it has not answered yet.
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
	var refusal *wireError
	s.refused = s.refused || errors.As(err, &refusal)
	current := h.endSubscription(ctx, client, s)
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

// endSubscription sends the held interactions to a stream that can still take them,
// and then removes its subscription, with none coming in between. It returns what the
// channel had become when that is why the stream ended, or else nil. ctx ends with
// client or once the hub has drained.
func (h *hub) endSubscription(ctx, client context.Context, s *stream) *channelRecord {
	for {
		current, done := h.unregister(client, s)
		switch {
		case done:
			return current
		case h.isDraining():
			h.sendLastClicks(client, s)
		default:
			h.sendClicks(s, func() bool { return h.mayDeliver(ctx, s) })
		}
	}
}

// feed feeds a stream over the workspace's Slack connections, one after the
// other. It returns when the stream has to end. Its error, if any, is why.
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
		if err != nil || ctx.Err() != nil || h.drained.Err() != nil || s.broken || s.refused || open.dropped.Err() == nil {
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
// then what happens live. It answers a client that has no answer yet before it
// sends the first item. Its error is that Slack refused a call or that the channel
// changed.
func (h *hub) feedOver(ctx context.Context, open *session, s *stream) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(open.dropped, cancel)()

	// Joining before the history is read leaves no gap between the two.
	open.join(s.sub)
	defer open.part(s.sub)
	history, err := h.threadReplies(ctx, s.request, s.pair)
	if err == nil {
		err = h.checkBeforeDelivery(ctx, s.request, s.pair)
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
	s.release = context.AfterFunc(s.ended, s.limitWrites)
	s.w.Header().Set("Content-Type", "text/event-stream")
	// The write deadline would also bind a next request on this connection.
	s.w.Header().Set("Connection", "close")
	s.w.WriteHeader(http.StatusOK)
	s.flush()
}

// limitWrites gives the writes from now on flushTimeout together.
func (s *stream) limitWrites() {
	_ = http.NewResponseController(s.w).SetWriteDeadline(time.Now().Add(flushTimeout))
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

// checkBeforeDelivery checks the channel. It outlasts temporary failures.
func (h *hub) checkBeforeDelivery(ctx context.Context, request *hubRequest, pair tokenPair) error {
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

// sendItems sends what the stream wants of the history, and then of what the
// subscription collects. It checks the channel before it sends an item that the
// subscription collected; the caller has checked it for the history. It returns
// once ctx has ended, a check has failed or a write has failed. The collected items
// that it did not send stay held; the history items do not.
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
			if !h.mayDeliver(ctx, s) {
				return
			}
			s.send(item)
			if s.broken {
				return
			}
		}
		s.sub.discardFirst()
	}
}

// sendClicks sends the held interactions to a stream that is about to end, and
// leaves the replies, which the history brings to the next one. It answers a client
// that has no answer yet before it sends the first. It stops when mayDeliver, which
// it calls before each, returns false. Those it cannot send stay held.
func (h *hub) sendClicks(s *stream, mayDeliver func() bool) {
	for !s.broken {
		item, exists := s.sub.first()
		if !exists {
			return
		}
		if item.interaction != nil {
			if !mayDeliver() {
				return
			}
			if !s.answered {
				if !s.sub.begin() {
					return
				}
				s.answer()
			}
			if s.ended.Err() != nil { // The check can have outlasted an earlier limit.
				s.limitWrites()
			}
			s.send(item)
			if s.broken {
				return
			}
		}
		s.sub.discardFirst()
	}
}

// sendLastClicks sends the held interactions once the hub drains, since the next
// hub does not have them. One check of the channel serves them all, since none
// arrives after it. That check takes at most slackTimeout, as a last Slack call does.
func (h *hub) sendLastClicks(client context.Context, s *stream) {
	s.lastSent = true
	<-h.drained.Done() // It follows soon once h.draining is set.
	h.mu.Lock()
	next := h.openings[s.sub.workspace]
	h.mu.Unlock()
	if next != nil {
		<-next.closed // Until then a last interaction can arrive.
	}
	ctx, cancel := context.WithTimeout(client, slackTimeout)
	defer cancel()
	h.sendClicks(s, sync.OnceValue(func() bool { return h.mayDeliver(ctx, s) }))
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

// mayDeliver checks the channel of a stream and outlasts temporary failures. On any
// other failure, which it marks the stream with, and when ctx has ended, it returns
// false.
func (h *hub) mayDeliver(ctx context.Context, s *stream) bool {
	err := h.checkBeforeDelivery(ctx, s.request, s.pair)
	var refusal *wireError
	if errors.As(err, &refusal) {
		s.refused = true
	}
	if ctx.Err() == nil && err != nil {
		h.log.Printf("workspace %q channel %q: ended a stream, since checking the channel failed: %q", s.request.Workspace, s.request.Channel, err.Error())
	}
	return ctx.Err() == nil && err == nil
}
