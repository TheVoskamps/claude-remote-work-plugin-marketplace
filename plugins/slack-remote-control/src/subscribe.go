package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"
)

// subscription collects the live replies of one thread for one stream.
type subscription struct {
	channel  string
	threadTS string
	arrived  chan struct{} // has an item when replies may be held

	mu   sync.Mutex
	held []threadMessage
}

func newSubscription(channel, threadTS string) *subscription {
	return &subscription{channel: channel, threadTS: threadTS, arrived: make(chan struct{}, 1)}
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

// subscribe streams a thread's replies until the Slack connection drops, the
// hub drains or the client leaves. It returns a failure only when it has not
// answered yet.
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
// connection. It returns false and no error when that connection drops before
// the answer.
func (h *hub) subscribeOnce(ctx context.Context, w http.ResponseWriter, request *hubRequest, pair tokenPair) (answered bool, err error) {
	open, err := h.openSession(ctx, request.Workspace, pair)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(open.dropped, cancel)()

	// Joining before the history is read leaves no gap between the two.
	sub := newSubscription(request.Channel, request.ThreadTS)
	open.join(sub)
	defer open.part(sub)
	history, err := h.threadReplies(ctx, request, pair)
	if ctx.Err() != nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	stream(ctx, w, request.After, history, sub)
	return true, nil
}

// threadReplies returns every reply people made in a thread, oldest first. It
// outlasts temporary failures.
func (h *hub) threadReplies(ctx context.Context, request *hubRequest, pair tokenPair) ([]threadMessage, error) {
	var replies []threadMessage
	var retry backoff
	for cursor := ""; ; {
		page, next, err := h.slack.threadPage(ctx, pair.Bot, request.Channel, request.ThreadTS, cursor)
		var refusal *slackRefusal
		switch {
		case err == nil:
		case temporary(err):
			h.log.Printf("workspace %q channel %q: reading a thread failed: %q", request.Workspace, request.Channel, err.Error())
			if err := retry.pause(ctx, err); err != nil {
				return nil, err
			}
			continue
		case errors.As(err, &refusal) && refusal.refusesToken():
			return nil, pairError(request.Workspace, &tokenFailure{"bot", err})
		default:
			return nil, &wireError{codeSlackError, fmt.Sprintf("Slack refused to read the thread in channel %s: %s", request.Channel, err)}
		}
		retry = backoff{}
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

// stream answers with the history and then what sub collects, each reply newer
// than after as one event and none twice. It returns once ctx has ended and the
// replies that arrived before that are sent, or when the client is gone.
func stream(ctx context.Context, w http.ResponseWriter, after string, history []threadMessage, sub *subscription) {
	connection := http.NewResponseController(w)
	// A client that has stopped reading cannot hold up a drain.
	defer context.AfterFunc(ctx, func() { _ = connection.SetWriteDeadline(time.Now().Add(flushTimeout)) })()
	w.Header().Set("Content-Type", "text/event-stream")
	// The write deadline would also bind a next request on this connection.
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)

	id := rand.Text()
	sent := map[string]bool{}
	for replies := history; ; {
		// Read before the replies are taken: none arrive once ctx has ended.
		ended := ctx.Err() != nil
		replies = append(replies, sub.take()...)
		for _, reply := range replies {
			if sent[reply.TS] || after != "" && compareTS(reply.TS, after) <= 0 {
				continue
			}
			sent[reply.TS] = true
			if _, err := fmt.Fprintf(w, "id: %s:%s\nevent: message\ndata: %s\n\n", id, reply.TS, reply.line); err != nil {
				return
			}
		}
		if err := connection.Flush(); err != nil || ended {
			return
		}
		replies = nil
		select {
		case <-sub.arrived:
		case <-ctx.Done():
		}
	}
}
