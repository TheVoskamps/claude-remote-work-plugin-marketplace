package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// opening is a workspace's wait for an open Socket Mode connection. Its session
// or its error is set before done closes.
type opening struct {
	done    chan struct{}
	session *session
	err     error // Slack refused the workspace's tokens
}

func newOpening() *opening { return &opening{done: make(chan struct{})} }

// session is one Socket Mode connection, from Slack's hello until it drops.
type session struct {
	dropped context.Context // done once the connection drops, with errReconnect as its cause when Slack asked for that
	drop    context.CancelCauseFunc

	mu            sync.Mutex
	subscriptions map[*subscription]bool
}

func newSession() *session {
	s := &session{subscriptions: map[*subscription]bool{}}
	s.dropped, s.drop = context.WithCancelCause(context.Background())
	return s
}

// errReconnect means that Slack ended a connection to have the hub make a new
// one.
var errReconnect = errors.New("slack asked for a new connection")

// toReconnect reports whether the connection dropped because Slack asked for a
// new one.
func (s *session) toReconnect() bool { return errors.Is(context.Cause(s.dropped), errReconnect) }

func (s *session) join(sub *subscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subscriptions[sub] = true
}

func (s *session) part(sub *subscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subscriptions, sub)
}

// deliver hands a message to every subscription to its thread.
func (s *session) deliver(message threadMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subscriptions {
		if sub.channel == message.Channel && message.isPersonsReply(sub.threadTS) {
			sub.hold(streamItem{reply: message})
		}
	}
}

// deliverInteraction hands the payload of an `interactive` envelope to every
// subscription to the thread of the message it is about.
func (s *session) deliverInteraction(envelopeID string, payload json.RawMessage) error {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subscriptions {
		if sub.channel == about.Channel.ID && sub.threadTS == about.Message.ThreadTS {
			sub.hold(streamItem{envelopeID: envelopeID, interaction: line.Bytes()})
		}
	}
	return nil
}

// openSession returns the workspace's open session, waiting for it as long as
// temporary failures last. It starts connecting when nothing does. Its error is
// Slack's refusal of the tokens, or ctx's.
func (h *hub) openSession(ctx context.Context, workspace string, pair tokenPair) (*session, error) {
	h.mu.Lock()
	next := h.openings[workspace]
	if next == nil {
		next = newOpening()
		h.openings[workspace] = next
		go h.keepConnected(workspace, pair, next)
	}
	h.mu.Unlock()
	select {
	case <-next.done:
		return next.session, next.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// keepConnected holds the workspace's Socket Mode connection open until the hub
// drains or Slack refuses the tokens. It settles next, the opening in
// h.openings, and puts a new one there each time the connection drops.
func (h *hub) keepConnected(workspace string, pair tokenPair, next *opening) {
	var retry backoff
	for {
		var open *session
		err := h.runConnection(h.drained, workspace, pair, func() *session {
			retry = backoff{}
			open = newSession()
			next.session = open
			close(next.done)
			h.log.Printf("workspace %q: connected to Slack", workspace)
			return open
		})
		switch {
		case h.drained.Err() != nil:
			if open != nil {
				open.drop(err)
			}
			return
		case open != nil:
			h.log.Printf("workspace %q: the connection to Slack dropped: %q", workspace, err.Error())
			// A subscriber that sees the drop must find the new opening.
			next = newOpening()
			h.setOpening(workspace, next)
			open.drop(err)
		case !temporary(err):
			next.err = pairError(workspace, err)
			h.setOpening(workspace, nil)
			close(next.done)
			return
		default:
			h.log.Printf("workspace %q: connecting to Slack failed: %q", workspace, err.Error())
			if retry.pause(h.drained, err) != nil {
				return
			}
		}
	}
}

func (h *hub) setOpening(workspace string, next *opening) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.openings[workspace] = next
}

// runConnection makes one Socket Mode connection and serves it until it drops.
// It calls opened once Slack's hello has arrived. It never returns nil.
func (h *hub) runConnection(ctx context.Context, workspace string, pair tokenPair, opened func() *session) error {
	endTurn, err := h.checks.take(ctx, workspace)
	if err != nil {
		return err
	}
	address, err := h.checkPair(ctx, workspace, pair)
	endTurn()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	silent := time.AfterFunc(slackTimeout, func() {
		cancel(fmt.Errorf("no hello from Slack within %s", slackTimeout))
	})
	defer silent.Stop()
	connection, err := h.slack.dialSocket(ctx, address)
	if err != nil {
		return err
	}
	defer func() { _ = connection.CloseNow() }()
	go keepPinging(ctx, connection, cancel)

	var open *session
	for {
		var envelope struct {
			Type       string          `json:"type"`
			EnvelopeID string          `json:"envelope_id"`
			Reason     string          `json:"reason"`
			Payload    json.RawMessage `json:"payload"`
		}
		_, data, err := connection.Read(ctx)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return errors.New("slack sent a message that is not its JSON")
		}
		if envelope.EnvelopeID != "" {
			acknowledgement, err := json.Marshal(map[string]string{"envelope_id": envelope.EnvelopeID})
			if err != nil {
				return err
			}
			if err := connection.Write(ctx, websocket.MessageText, acknowledgement); err != nil {
				return err
			}
		}
		switch envelope.Type {
		case "hello":
			if open == nil {
				silent.Stop()
				open = opened()
			}
		case "disconnect":
			// With any other reason Slack wants the hub to connect again.
			if envelope.Reason == "link_disabled" {
				return errors.New("slack ended it: Socket Mode is turned off for the app")
			}
			return fmt.Errorf("%w: %s", errReconnect, envelope.Reason)
		case "events_api":
			var payload struct {
				Event threadMessage `json:"event"`
			}
			if err := json.Unmarshal(envelope.Payload, &payload); err != nil {
				h.log.Printf("workspace %q: an event is not a message: %q", workspace, err.Error())
			} else if open != nil {
				open.deliver(payload.Event)
			}
		case eventInteractive:
			if open == nil {
				continue
			}
			if err := open.deliverInteraction(envelope.EnvelopeID, envelope.Payload); err != nil {
				h.log.Printf("workspace %q: an interaction is not about a message: %q", workspace, err.Error())
			}
		}
	}
}

// dialSocket connects to the URL connectionsOpen returned. Its error leaves the
// URL out.
func (s *slackClient) dialSocket(ctx context.Context, address string) (*websocket.Conn, error) {
	connection, response, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPClient: s.http})
	if err != nil {
		if response != nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusTooManyRequests {
				return nil, &slackRateLimit{retryAfter(response.Header.Get("Retry-After"))}
			}
		}
		var withURL *url.Error
		if errors.As(err, &withURL) {
			err = withURL.Err
		}
		return nil, fmt.Errorf("opening the WebSocket: %w", err)
	}
	// By default the library closes the connection on a message over 32 KiB,
	// which an envelope can exceed.
	connection.SetReadLimit(-1)
	return connection, nil
}

// keepPinging pings until ctx ends, and ends it when a ping gets no answer.
func keepPinging(ctx context.Context, connection *websocket.Conn, cancel context.CancelCauseFunc) {
	ticks := time.NewTicker(pingInterval)
	defer ticks.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
		limited, stop := context.WithTimeout(ctx, pingTimeout)
		err := connection.Ping(limited)
		stop()
		if err != nil {
			cancel(fmt.Errorf("a ping got no answer: %w", err))
			return
		}
	}
}
