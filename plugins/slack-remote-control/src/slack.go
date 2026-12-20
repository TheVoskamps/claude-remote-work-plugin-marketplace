package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// slackRefusal is Slack's answer `ok: false`. Its text is Slack's error.
type slackRefusal struct{ reason string }

func (r *slackRefusal) Error() string { return r.reason }

// slackRateLimit is HTTP 429 with the wait Slack asks for.
type slackRateLimit struct{ retryAfter time.Duration }

func (l *slackRateLimit) Error() string {
	return fmt.Sprintf("Slack asks to wait %s before the next call", l.retryAfter)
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

// connectionsOpen checks an app-level token. The connection URL Slack answers
// with goes unused.
func (s *slackClient) connectionsOpen(ctx context.Context, appToken string) error {
	return s.call(ctx, "apps.connections.open", appToken, struct{}{}, &struct{}{})
}

// slackMessage names a message in Slack.
type slackMessage struct {
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

func (s *slackClient) postMessage(ctx context.Context, botToken, channel, text string) (slackMessage, error) {
	var posted slackMessage
	arguments := map[string]string{"channel": channel, "text": text}
	err := s.call(ctx, "chat.postMessage", botToken, arguments, &posted)
	return posted, err
}

// call makes one Web API call and decodes Slack's answer into result. It
// returns a *slackRefusal or a *slackRateLimit when Slack gave one of those
// answers, and another error when Slack gave none.
func (s *slackClient) call(ctx context.Context, method, token string, arguments, result any) error {
	payload, err := json.Marshal(arguments)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+method, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("calling %s: %w", method, err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	response, err := s.http.Do(request)
	if err != nil {
		return noSlackAnswer(method, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusTooManyRequests {
		return &slackRateLimit{retryAfter(response.Header.Get("Retry-After"))}
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return noSlackAnswer(method, err)
	}
	var envelope struct {
		OK    *bool  `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.OK == nil {
		return fmt.Errorf("answer to %s, with HTTP status %d, is not Slack's JSON", method, response.StatusCode)
	}
	if !*envelope.OK {
		return &slackRefusal{envelope.Error}
	}
	if err := json.Unmarshal(body, result); err != nil {
		return fmt.Errorf("answer to %s is not Slack's JSON", method)
	}
	return nil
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
