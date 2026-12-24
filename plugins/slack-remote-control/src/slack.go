package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// slackRefusal is Slack's answer `ok: false` to a method. Its text is Slack's
// error alone.
type slackRefusal struct{ method, reason string }

func (r *slackRefusal) Error() string { return r.reason }

// slackRateLimit is HTTP 429 with the wait Slack asks for.
type slackRateLimit struct{ retryAfter time.Duration }

func (l *slackRateLimit) Error() string {
	return fmt.Sprintf("Slack asks to wait %s before the next call", l.retryAfter)
}

// temporary reports whether a failed Slack call may succeed when it is made
// again: Slack gave no usable answer, or an error that names a passing trouble.
// The hub's own answer to a client is no such failure.
func temporary(err error) bool {
	var answer *wireError
	if errors.As(err, &answer) {
		return false
	}
	var refusal *slackRefusal
	if !errors.As(err, &refusal) {
		return true
	}
	switch refusal.reason {
	case "internal_error", "fatal_error", "service_unavailable", "ratelimited", "team_added_to_org",
		"external_channel_migrating":
		return true
	}
	return false
}

// refusesToken reports whether a refusal is about the token of the call or the
// account it belongs to. One about the network, the workspace as a whole, the
// channel or the arguments is not.
func (r *slackRefusal) refusesToken() bool {
	switch r.reason {
	case "not_authed", "invalid_auth", "account_inactive", "token_expired", "token_revoked",
		"not_allowed_token_type", "missing_scope", "no_permission", "team_access_not_granted",
		"two_factor_setup_required":
		return true
	}
	return false
}

// backoff gives the waits between tries of a call that meets temporary
// failures. Its zero value starts at retryWait.
type backoff struct{ last time.Duration }

// next returns the wait after a try that failed with err.
func (b *backoff) next(err error) time.Duration {
	var limit *slackRateLimit
	if errors.As(err, &limit) {
		return limit.retryAfter
	}
	b.last = min(max(2*b.last, retryWait), maxRetryWait)
	return b.last
}

// pause waits before the next try. It returns ctx's error when ctx ends first.
func (b *backoff) pause(ctx context.Context, err error) error {
	select {
	case <-time.After(b.next(err)):
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

type slackClient struct {
	baseURL string
	http    *http.Client
}

func newSlackClient() *slackClient {
	baseURL := os.Getenv(slackAPIEnv)
	if baseURL == "" {
		baseURL = defaultSlackAPI
	}
	return &slackClient{
		baseURL: strings.TrimRight(baseURL, "/") + "/",
		http: &http.Client{
			Timeout: slackTimeout,
			// Following a redirect would call another base URL.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type slackTeam struct {
	ID   string `json:"team_id"`
	Name string `json:"team"`
}

// authTest checks a bot token and returns the workspace it belongs to.
func (s *slackClient) authTest(ctx context.Context, botToken string) (slackTeam, error) {
	var team slackTeam
	err := s.call(ctx, "auth.test", botToken, struct{}{}, &team)
	return team, err
}

// connectionsOpen checks an app-level token and returns the URL of a new Socket
// Mode connection. The URL lets anyone connect, so it must not be logged.
func (s *slackClient) connectionsOpen(ctx context.Context, appToken string) (string, error) {
	var answer struct {
		URL string `json:"url"`
	}
	err := s.call(ctx, "apps.connections.open", appToken, struct{}{}, &answer)
	if err == nil && answer.URL == "" {
		err = errors.New("answer to apps.connections.open has no URL")
	}
	return answer.URL, err
}

// slackMessage names a message in Slack.
type slackMessage struct {
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

// messageContent is a message to post or to rewrite.
type messageContent struct {
	Channel  string
	ThreadTS string // the thread to post in, if any
	TS       string // the message to rewrite, if any
	Text     string
	Blocks   json.RawMessage // nil for none
}

// sendMessage posts a message, or rewrites the one that content names.
func (s *slackClient) sendMessage(ctx context.Context, botToken string, content messageContent) (slackMessage, error) {
	var sent slackMessage
	method := "chat.postMessage"
	arguments := map[string]any{"channel": content.Channel, "text": content.Text}
	if content.ThreadTS != "" {
		arguments["thread_ts"] = content.ThreadTS
	}
	if content.TS != "" {
		method = "chat.update"
		arguments["ts"] = content.TS
	}
	if content.Blocks != nil {
		arguments["blocks"] = content.Blocks
	}
	err := s.call(ctx, method, botToken, arguments, &sent)
	return sent, err
}

// channelInfo returns what a channel is now. Its At is the time of Slack's
// answer by Slack's clock, and empty when the answer has none.
func (s *slackClient) channelInfo(ctx context.Context, botToken, channel string) (channelRecord, error) {
	var answer struct {
		Channel struct {
			Name        string `json:"name"`
			IsPrivate   bool   `json:"is_private"`
			IsExtShared bool   `json:"is_ext_shared"`
			IsOrgShared bool   `json:"is_org_shared"`
		} `json:"channel"`
	}
	header, err := s.sendForm(ctx, "conversations.info", botToken, url.Values{"channel": {channel}}, &answer)
	var refusal *slackRefusal
	switch {
	case errors.As(err, &refusal) && refusal.reason == "missing_scope":
		return channelRecord{}, fmt.Errorf("%w; the Slack app lacks the scopes `channels:read` and `groups:read`: "+
			"add them under App Manifest in the app's settings and install the app again", err)
	case err != nil:
		return channelRecord{}, err
	case answer.Channel.Name == "":
		return channelRecord{}, errors.New("answer to conversations.info names no channel")
	}
	current := channelRecord{
		Name:       answer.Channel.Name,
		Visibility: visibilityOf(answer.Channel.IsPrivate, answer.Channel.IsExtShared, answer.Channel.IsOrgShared),
	}
	if at, err := http.ParseTime(header.Get("Date")); err == nil {
		current.At = recordTime(at)
	}
	return current, nil
}

// threadMessage is a message as Slack describes it, in a thread's history or in
// an event.
type threadMessage struct {
	Type     string `json:"type"`
	Subtype  string `json:"subtype"`
	BotID    string `json:"bot_id"`
	Channel  string `json:"channel"` // only an event has it
	ThreadTS string `json:"thread_ts"`
	TS       string `json:"ts"`

	line []byte // the whole object as JSON without line breaks
}

func (m *threadMessage) UnmarshalJSON(data []byte) error {
	type fields threadMessage
	if err := json.Unmarshal(data, (*fields)(m)); err != nil {
		return err
	}
	var line bytes.Buffer
	if err := json.Compact(&line, data); err != nil {
		return err
	}
	m.line = line.Bytes()
	return nil
}

// isPersonsReply reports whether the message is a reply a person made in the
// thread with the root message threadTS.
func (m *threadMessage) isPersonsReply(threadTS string) bool {
	if m.Type != "message" || m.BotID != "" || m.ThreadTS != threadTS || m.TS == threadTS {
		return false
	}
	switch m.Subtype {
	case "", "file_share", "thread_broadcast":
		return true
	}
	return false
}

// compareTS orders two of Slack's message times, which have a fraction of fixed
// length.
func compareTS(a, b string) int {
	aSeconds, aFraction, _ := strings.Cut(a, ".")
	bSeconds, bFraction, _ := strings.Cut(b, ".")
	return cmp.Or(
		cmp.Compare(len(aSeconds), len(bSeconds)),
		strings.Compare(aSeconds, bSeconds),
		strings.Compare(aFraction, bFraction),
	)
}

// beforeTS returns the message time just before ts.
func beforeTS(ts string) string {
	digits := []byte(ts)
	for at := len(digits) - 1; at >= 0; at-- {
		if digits[at] == '.' {
			continue
		}
		if digits[at] > '0' {
			digits[at]--
			break
		}
		digits[at] = '9'
	}
	return string(digits)
}

// threadPage returns one page of a thread, its root message included, and the
// cursor of the next page, which is empty after the last one.
func (s *slackClient) threadPage(ctx context.Context, botToken, channel, threadTS, cursor string) ([]threadMessage, string, error) {
	var page struct {
		Messages []threadMessage `json:"messages"`
		Metadata struct {
			NextCursor string `json:"next_cursor"`
		} `json:"response_metadata"`
	}
	arguments := url.Values{"channel": {channel}, "ts": {threadTS}}
	if cursor != "" {
		arguments.Set("cursor", cursor)
	}
	_, err := s.sendForm(ctx, "conversations.replies", botToken, arguments, &page)
	return page.Messages, page.Metadata.NextCursor, err
}

// sendForm makes one Web API call with form arguments, as send does. Slack
// ignores a JSON body for conversations.info and conversations.replies.
func (s *slackClient) sendForm(ctx context.Context, method, token string, arguments url.Values, result any) (http.Header, error) {
	return s.send(ctx, method, token, "application/x-www-form-urlencoded", []byte(arguments.Encode()), result)
}

// call makes one Web API call with JSON arguments, as send does.
func (s *slackClient) call(ctx context.Context, method, token string, arguments, result any) error {
	payload, err := json.Marshal(arguments)
	if err != nil {
		return err
	}
	_, err = s.send(ctx, method, token, "application/json; charset=utf-8", payload, result)
	return err
}

// send makes one Web API call, decodes Slack's answer into result and returns
// the answer's header. Its error is a *slackRefusal or a *slackRateLimit when
// Slack gave one of those answers, and another error when Slack gave none.
func (s *slackClient) send(ctx context.Context, method, token, contentType string, payload []byte, result any) (http.Header, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+method, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("calling %s: %w", method, err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", contentType)
	response, err := s.http.Do(request)
	if err != nil {
		return nil, noSlackAnswer(method, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusTooManyRequests {
		return nil, &slackRateLimit{retryAfter(response.Header.Get("Retry-After"))}
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, noSlackAnswer(method, err)
	}
	var envelope struct {
		OK    *bool  `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.OK == nil {
		return nil, fmt.Errorf("answer to %s, with HTTP status %d, is not Slack's JSON", method, response.StatusCode)
	}
	if !*envelope.OK {
		return nil, &slackRefusal{method, envelope.Error}
	}
	if err := json.Unmarshal(body, result); err != nil {
		return nil, fmt.Errorf("answer to %s is not Slack's JSON", method)
	}
	return response.Header, nil
}

func noSlackAnswer(method string, err error) error {
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return fmt.Errorf("no answer from Slack to %s within %s", method, slackTimeout)
	}
	return fmt.Errorf("no answer from Slack to %s: %w", method, err)
}

// retryAfter reads the header Slack sends with HTTP 429, a number of seconds.
// Without a usable number it is one second.
func retryAfter(header string) time.Duration {
	seconds, err := strconv.ParseUint(header, 10, 31)
	if err != nil {
		return time.Second
	}
	return time.Duration(seconds) * time.Second
}
