package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func channelBody(workspace, channel string) string {
	body, _ := json.Marshal(hubRequest{Op: opChannel, Workspace: workspace, Channel: channel})
	return string(body)
}

func TestErrorTable(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set(slackTimeoutEnv, "300ms")
	w.store("T1", goodPair("T1"))
	w.store("T2", tokenPair{App: "xapp-good-T2", Bot: "xoxb-bad-T2"})
	w.store("T3", tokenPair{App: "xapp-bad-T3", Bot: "xoxb-good-T3"})
	w.startHub()
	release := make(chan struct{})
	defer close(release)
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		switch call.channel {
		case "Cerror":
			return slackAnswer{body: `{"ok":false,"error":"not_in_channel"}`}
		case "Cscope":
			return slackAnswer{body: `{"ok":false,"error":"missing_scope"}`}
		case "Chtml":
			return slackAnswer{status: 500, body: "<html>"}
		case "Cnotok":
			return slackAnswer{body: "{}"}
		case "Csilent":
			<-release
		}
		return slackAnswer{}
	})

	good := postBody("T1", "C1", "hello")
	response, body := w.request(nil, "POST", "/", version, good)
	if response.StatusCode != 200 || !regexp.MustCompile(`^\{"channel":"C1","ts":"\d+\.0"\}$`).MatchString(body) {
		t.Errorf("a post answers %d %s", response.StatusCode, body)
	}
	for _, test := range []struct{ method, path, speaks, body, code, says string }{
		{"GET", "/", version, good, codeBadRequest, "GET"},
		{"POST", "/post", version, good, codeBadRequest, "/post"},
		{"POST", "/", "", good, codeBadRequest, protocolHeader},
		{"POST", "/", version, "op=post", codeBadRequest, "JSON"},
		{"POST", "/", version, "{}", codeBadRequest, "op"},
		{"POST", "/", version, `{"op":"post","workspace":"T1","channel":"C1"}`, codeBadRequest, "text"},
		{"POST", "/", version, postBody("", "C1", "x"), codeBadRequest, "workspace"},
		{"POST", "/", version, postBody("T1", "", "x"), codeBadRequest, "channel"},
		{"POST", "/", version, subscribeBody("T1", "C1", "", ""), codeBadRequest, "thread_ts"},
		{"POST", "/", version, `{"op":"post","workspace":"T1","channel":"C1","text":"x"}`, codeBadRequest, "approved"},
		{"POST", "/", version, `{"op":"subscribe","workspace":"T1","channel":"C1","thread_ts":"1.0"}`, codeBadRequest, "approved"},
		{"POST", "/", version, subscribeAs(channelRecord{"", "private", "2026-12-18T09:30:00Z"}, "T1", "C1", "1.0", ""), codeBadRequest, "name"},
		{"POST", "/", version, subscribeAs(channelRecord{"C1", "secret", "2026-12-18T09:30:00Z"}, "T1", "C1", "1.0", ""), codeBadRequest, "visibility"},
		{"POST", "/", version, subscribeAs(channelRecord{"C1", "private", "soon"}, "T1", "C1", "1.0", ""), codeBadRequest, "time"},
		{"POST", "/", version, channelBody("", "C1"), codeBadRequest, "workspace"},
		{"POST", "/", version, channelBody("T1", ""), codeBadRequest, "channel"},
		{"POST", "/", version, channelBody("T9", "C1"), codeNoTokens, "T9"},
		{"POST", "/", version, channelBody("T2", "C1"), codeTokensRefused, "bot token of workspace T2: invalid_auth"},
		{"POST", "/", version, channelBody("T1", "Cerror"), codeSlackError, "not_in_channel"},
		{"POST", "/", version, channelBody("T1", "Cscope"), codeTokensRefused, "missing_scope; the Slack app lacks the scopes `channels:read` and `groups:read`"},
		{"POST", "/", version, channelBody("T1", "Csilent"), codeSlackUnreachable, "within 300ms"},
		{"POST", "/", version, subscribeBody("T9", "C1", "1.0", ""), codeNoTokens, "T9"},
		{"POST", "/", version, subscribeBody("T2", "C1", "1.0", ""), codeTokensRefused, "bot token of workspace T2: invalid_auth"},
		{"POST", "/", version, subscribeBody("T3", "C1", "1.0", ""), codeTokensRefused, "app-level token of workspace T3: invalid_auth"},
		{"POST", "/", version, subscribeBody("T1", "Cerror", "1.0", ""), codeSlackError, "not_in_channel"},
		{"POST", "/", version, `{"op":"dance"}`, codeUnknownOp, "dance"},
		{"POST", "/", version, postBody("T9", "C1", "x"), codeNoTokens, "T9"},
		{"POST", "/", version, postBody("T2", "C1", "x"), codeTokensRefused, "bot token of workspace T2: invalid_auth"},
		{"POST", "/", version, postBody("T3", "C1", "x"), codeTokensRefused, "app-level token of workspace T3: invalid_auth"},
		{"GET", "/", "", good, codeBadRequest, "GET"},
		{"POST", "/post", "", good, codeBadRequest, "/post"},
		{"POST", "/", "new", good, codeBadRequest, `"new"`},
		{"POST", "/", version, `{"op":"update","workspace":"T1","channel":"C1","text":"x"}`, codeBadRequest, "ts"},
		{"POST", "/", version, `{"op":"update","workspace":"T1","channel":"C1","text":"x","ts":"1.0"}`, codeBadRequest, "approved"},
		{"POST", "/", version, `{"op":"end","workspace":"T1","channel":"C1","text":"x"}`, codeBadRequest, "thread_ts"},
		{"POST", "/", version, `{"op":"end","workspace":"T1","channel":"C1","text":"x","thread_ts":"1.0"}`, codeBadRequest, "approved"},
		{"POST", "/", version, postBody("T1", "Cerror", "x"), codeSlackError, "not_in_channel"},
		{"POST", "/", version, postBody("T1", "Chtml", "x"), codeSlackUnreachable, "500"},
		{"POST", "/", version, postBody("T1", "Cnotok", "x"), codeSlackUnreachable, "JSON"},
		{"POST", "/", version, postBody("T1", "Csilent", "x"), codeSlackUnreachable, "within 300ms"},
	} {
		response, body := w.request(nil, test.method, test.path, test.speaks, test.body)
		if says := wantCode(t, response, body, test.code); !strings.Contains(says, test.says) {
			t.Errorf("the message is %q; want it to say %q", says, test.says)
		}
		if got := response.Header.Get("Upgrade"); got != "" {
			t.Errorf("%s: the Upgrade header is %q", test.code, got)
		}
	}
}

func TestClientsStartOneHub(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1", "C2")
	var clients sync.WaitGroup
	for i := range 8 {
		clients.Go(func() {
			channel := []string{"C1", "C2"}[i%2]
			if status, _, stderr := w.start("post", "--repo=h/o/"+channel, "x").ended(t); status != 0 {
				t.Errorf("a client fails: %s", stderr)
			}
		})
	}
	clients.Wait()
	if got := len(w.slack.made("chat.postMessage")); got != 8 {
		t.Errorf("Slack got %d posts", got)
	}
	if w.hubsStarted() != 1 || len(w.slack.made("auth.test")) != 1 {
		t.Errorf("%d hubs started and checked the tokens %d times", w.hubsStarted(), len(w.slack.made("auth.test")))
	}
	if status, stdout, stderr := w.run(hubSubcommand); status != 0 || stdout+stderr != "" {
		t.Errorf("a second hub exits %d, writing %q and %q", status, stdout, stderr)
	}
}

func TestStaleSocketIsReplaced(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1")
	first := w.startHub()
	first.Process.Kill()
	<-first.done
	if _, err := os.Stat(filepath.Join(w.state, socketFileName)); err != nil {
		t.Fatal("the killed hub left no socket to test with")
	}
	w.post("C1", "x")
}

func TestHubOutlivesItsClientsGroup(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1")
	sending, release := make(chan struct{}, 1), make(chan struct{})
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.text == "held" {
			sending <- struct{}{}
			<-release
		}
		return slackAnswer{}
	})
	client := w.start("post", "--repo=h/o/C1", "held")
	<-sending
	if err := syscall.Kill(-client.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-client.done
	close(release)
	w.post("C1", "after")
	if w.hubsStarted() != 1 {
		t.Errorf("%d hubs started", w.hubsStarted())
	}
}

func TestRefusedPairEndsOnlyTheHubItsClientStarted(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T2", tokenPair{App: "xapp-good-T2", Bot: "xoxb-bad-T2"}, "5m", "C2")
	if status, _, stderr := w.run("post", "--repo=h/o/C2", "x"); status != 1 || !strings.Contains(stderr, "T2: invalid_auth") {
		t.Errorf("post exits %d with %q", status, stderr)
	}
	eventually(t, "the hub exits", func() bool { return !w.hubRunning() })

	w.store("T1", goodPair("T1"))
	hub := w.startHub()
	checks := len(w.slack.made("auth.test"))
	for range 2 {
		w.run("post", "--repo=h/o/C2", "x")
	}
	if got := len(w.slack.made("auth.test")) - checks; got != 2 {
		t.Errorf("two requests checked the refused pair %d times", got)
	}
	if response, body := w.request(nil, "POST", "/", version, postBody("T1", "C1", "x")); response.StatusCode != 200 {
		t.Errorf("the other workspace gets %s", body)
	}
	select {
	case <-hub.done:
		t.Error("a hub no client started exited")
	default:
	}
}

func TestMissingPairEndsTheHubOnceNoClientIsConnected(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T9", goodPair("T9"), "5m", "C9")
	w.store("T1", goodPair("T1"))
	holding, release := make(chan struct{}), make(chan struct{})
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "auth.test" && strings.HasSuffix(call.token, "T9") {
			close(holding)
			<-release
			return slackAnswer{body: `{"ok":false,"error":"account_inactive"}`}
		}
		return slackAnswer{}
	})
	client := w.start("post", "--repo=h/o/C9", "x")
	<-holding
	other, err := w.dial(context.Background(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	// The hub counts a connection once it has accepted it, which a dial does
	// not wait for and an answer proves.
	if response, body := w.request(clientOver(other), "POST", "/", version, postBody("T1", "C1", "x")); response.StatusCode != 200 {
		t.Errorf("the other client gets %s", body)
	}
	close(release)
	if status, _, stderr := client.ended(t); status != 1 || !strings.Contains(stderr, "account_inactive") {
		t.Errorf("post exits %d with %q", status, stderr)
	}
	if response, body := w.request(nil, "POST", "/", version, postBody("T1", "C1", "x")); response.StatusCode != 200 {
		t.Errorf("with a client still connected the hub answers %s", body)
	}
	other.Close()
	eventually(t, "the hub exits", func() bool { return !w.hubRunning() })
}

func TestFailedEndEndsTheHubItsClientStarted(t *testing.T) {
	t.Parallel()
	for name, pair := range map[string]*tokenPair{
		"missing": nil, "refused": {App: "xapp-good-T1", Bot: "xoxb-bad-T1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.routed("T2", goodPair("T2"), "5m", "C2")
			if pair != nil {
				w.store("T1", *pair)
			}
			w.set(starterEnv, "me")
			w.startHub()
			for _, starter := range []string{"another", "me"} {
				request, _ := http.NewRequest("POST", "http://hub/", strings.NewReader(endBody("over")))
				request.Header.Set(protocolHeader, version)
				request.Header.Set(starterHeader, starter)
				client := &http.Client{Transport: &http.Transport{DialContext: w.dial, DisableKeepAlives: true}}
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				if starter == "me" {
					break
				}
				time.Sleep(200 * time.Millisecond)
				if !w.hubRunning() {
					t.Fatal("the end of another client ended the hub")
				}
			}
			eventually(t, "the hub exits", func() bool { return !w.hubRunning() })
		})
	}
}

func TestHubWithoutAPairPostsAnEndFirst(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T9", goodPair("T9"), "5m", "C9")
	w.store("T1", goodPair("T1"))
	refusing, refuse, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		switch {
		case call.method == "auth.test" && strings.HasSuffix(call.token, "T9"):
			close(refusing)
			<-refuse
			return slackAnswer{body: `{"ok":false,"error":"account_inactive"}`}
		case call.method == "conversations.info":
			<-release
		}
		return slackAnswer{}
	})
	client := w.start("post", "--repo=h/o/C9", "x")
	<-refusing
	if response, body := w.request(nil, "POST", "/", version, endBody("over")); response.StatusCode != 202 {
		t.Errorf("end answers %s", body)
	}
	close(refuse)
	if status, _, stderr := client.ended(t); status != 1 || !strings.Contains(stderr, "account_inactive") {
		t.Errorf("post exits %d with %q", status, stderr)
	}
	time.Sleep(200 * time.Millisecond)
	if !w.hubRunning() {
		t.Error("the hub exited with an end to post")
	}
	close(release)
	if posts := w.notices(1); posts[0].text != "over" {
		t.Errorf("Slack got %v", posts)
	}
	eventually(t, "the hub exits", func() bool { return !w.hubRunning() })
}

func TestRateLimit(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1", "C2")
	var mu sync.Mutex
	var attempts []time.Time
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		mu.Lock()
		defer mu.Unlock()
		if call.text == "one" {
			attempts = append(attempts, time.Now())
			if len(attempts) < 4 {
				return slackAnswer{status: 429, retryAfter: "1", body: `{"ok":false,"error":"ratelimited"}`}
			}
		}
		return slackAnswer{}
	})
	tried := func() bool { mu.Lock(); defer mu.Unlock(); return len(attempts) > 0 }

	first := w.start("post", "--repo=h/o/C1", "one")
	eventually(t, "the first post is tried", tried)
	gone := w.queue("C1", "gone")
	second := w.start("post", "--repo=h/o/C1", "two")
	w.post("C2", "elsewhere")
	gone.Close()
	for _, client := range []*process{first, second} {
		if status, _, stderr := client.ended(t); status != 0 {
			t.Errorf("a queued post fails: %s", stderr)
		}
	}
	if got := w.slack.texts(); !regexp.MustCompile(`^one (one )*elsewhere (one )+two$`).MatchString(got) || strings.Count(got, "one") != 4 {
		t.Errorf("Slack got %q", got)
	}
	for i := 1; i < len(attempts); i++ {
		if wait := attempts[i].Sub(attempts[i-1]); wait < time.Second {
			t.Errorf("try %d came after %s", i, wait)
		}
	}
}

// queue sends a post over a connection the test can close, without waiting
// for the answer.
func (w *world) queue(channel, text string) net.Conn {
	w.t.Helper()
	return w.queueBody(postBody("T1", channel, text))
}

func (w *world) queueBody(body string) net.Conn {
	w.t.Helper()
	connection, err := w.dial(context.Background(), "", "")
	if err != nil {
		w.t.Fatal(err)
	}
	request, _ := http.NewRequest("POST", "http://hub/", strings.NewReader(body))
	request.Header.Set(protocolHeader, version)
	if err := request.Write(connection); err != nil {
		w.t.Fatal(err)
	}
	return connection
}

func TestIdleTimeout(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "0", "C1")
	w.post("C1", "x")
	eventually(t, "the hub with timeout 0 exits", func() bool { return !w.hubRunning() })

	w.routed("T1", goodPair("T1"), "5m", "C1")
	w.post("C1", "x")
	w.routed("T1", goodPair("T1"), "0", "C1")
	w.post("C1", "x")
	time.Sleep(300 * time.Millisecond)
	if !w.hubRunning() || w.hubsStarted() != 2 {
		t.Error("an edit to idle-timeout reached the running hub")
	}
	if err := syscall.Kill(w.hubPID(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the hub is gone", func() bool { return !w.hubRunning() })

	w.routed("T1", goodPair("T1"), "700ms", "C1")
	w.startHub()
	posted := time.Now()
	w.request(nil, "POST", "/", version, postBody("T1", "C1", "x"))
	eventually(t, "the hub exits", func() bool { return !w.hubRunning() })
	if waited := time.Since(posted); waited < 700*time.Millisecond {
		t.Errorf("the hub exited after %s", waited)
	}
}

func TestRestart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1", "C2", "C3")
	sending, release := make(chan struct{}), make(chan struct{})
	var limited sync.Once
	limitedSeen := make(chan struct{})
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		switch call.text {
		case "sent":
			close(sending)
			<-release
		case "limited":
			answer := slackAnswer{}
			limited.Do(func() {
				close(limitedSeen)
				<-release
				answer = slackAnswer{status: 429, retryAfter: "3600"}
			})
			return answer
		}
		return slackAnswer{}
	})
	sent := w.start("post", "--repo=h/o/C1", "sent")
	<-sending
	queued := w.start("post", "--repo=h/o/C1", "queued")
	meetsLimit := w.start("post", "--repo=h/o/C2", "limited")
	<-limitedSeen
	firstHub := w.hubPID()

	// One connection that is open before the restart and used after it.
	open, err := w.dial(context.Background(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()

	if response, body := w.request(nil, "POST", "/", version, `{"op":"restart"}`); response.StatusCode != 200 || body != "{}" {
		t.Errorf("restart answers %d %s", response.StatusCode, body)
	}
	if !w.hubRunning() {
		t.Error("the hub was gone before its last Slack call finished")
	}
	response, body := w.request(clientOver(open), "POST", "/", version, postBody("T1", "C3", "refused"))
	wantCode(t, response, body, codeSendAgain)
	late := w.start("post", "--repo=h/o/C3", "late")
	time.Sleep(200 * time.Millisecond)
	close(release)

	for _, client := range []*process{sent, queued, meetsLimit, late} {
		if status, _, stderr := client.ended(t); status != 0 {
			t.Errorf("%v fails: %s", client.Args[1:], stderr)
		}
	}
	got := strings.Fields(w.slack.texts())
	slices.Sort(got)
	if want := []string{"late", "limited", "limited", "queued", "sent"}; !slices.Equal(got, want) {
		t.Errorf("Slack got %v; want %v", got, want)
	}
	if w.hubsStarted() != 2 || w.hubPID() == firstHub {
		t.Errorf("%d hubs started", w.hubsStarted())
	}
}

func TestHubReportsItsFailure(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1")
	if err := os.Chmod(filepath.Join(w.state, tokensFileName), 0o644); err != nil {
		t.Fatal(err)
	}
	status, _, stderr := w.run("post", "--repo=h/o/C1", "x")
	if status != 1 || !strings.HasPrefix(stderr, "slack-remote-control: ") || !strings.Contains(stderr, "0644") || strings.Count(stderr, "\n") != 1 {
		t.Errorf("post exits %d with %q", status, stderr)
	}
	if w.hubRunning() {
		t.Error("the hub runs")
	}
}

func TestNoHubInTime(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1")
	w.set(hubWaitEnv, "600ms")
	lock, err := lockFile(filepath.Join(w.state, hubLockName), false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	status, _, stderr := w.run("post", "--repo=h/o/C1", "x")
	if status != 1 || !strings.Contains(stderr, "no hub took the request within 600ms") {
		t.Errorf("post exits %d with %q", status, stderr)
	}

	// A socket whose hub accepts nothing.
	listener, err := net.Listen("unix", filepath.Join(w.state, socketFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	status, _, stderr = w.run("post", "--repo=h/o/C1", "x")
	if status != 1 || !strings.Contains(stderr, "no hub took the request within 600ms") {
		t.Errorf("post exits %d with %q", status, stderr)
	}
}

func TestOneEventIsOneLogLine(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	const forged = "\r\nforged"
	workspace := "T1" + forged
	w.store(workspace, goodPair("T1"))
	w.startHub()
	var limited sync.Once
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method != "chat.postMessage" {
			return slackAnswer{}
		}
		switch call.channel {
		case "Cposted" + forged:
			return slackAnswer{body: `{"ok":true,"channel":"C1\r\nforged","ts":"1.0\r\nforged"}`}
		case "Crefused" + forged:
			return slackAnswer{body: `{"ok":false,"error":"no\r\nforged"}`}
		case "Climited" + forged:
			answer := slackAnswer{}
			limited.Do(func() { answer = slackAnswer{status: 429, retryAfter: "0"} })
			return answer
		}
		return slackAnswer{}
	})
	for _, post := range []struct {
		workspace, channel string
		status             int
	}{
		{workspace, "Cposted", 200},
		{workspace, "Crefused", 502},
		{workspace, "Climited", 200},
		{"T9" + forged, "C1", 409},
	} {
		response, body := w.request(nil, "POST", "/", version, postBody(post.workspace, post.channel+forged, "x"))
		if response.StatusCode != post.status {
			t.Errorf("a post to %s answers %d %s", post.channel, response.StatusCode, body)
		}
	}

	wants := []string{"started", "accepted the tokens", "posted", codeSlackError, "rate limited", "posted", codeNoTokens}
	lines := strings.Split(strings.TrimSuffix(w.log(), "\n"), "\n")
	if len(lines) != len(wants) {
		t.Fatalf("%d events gave %d log lines: %q", len(wants), len(lines), lines)
	}
	for i, want := range wants {
		if !regexp.MustCompile(`^\S+ \S+ \[\d+\] [^\r]*$`).MatchString(lines[i]) || !strings.Contains(lines[i], want) {
			t.Errorf("log line %d is %q; want it to say %q", i, lines[i], want)
		}
	}
}

func TestNothingSecretOnDisk(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1")
	w.startHub()
	if len(w.slack.made("auth.test")) != 0 {
		t.Error("the hub checked tokens before the first request")
	}
	w.post("C1", "my-message")
	w.slack.setAnswer(func(slackCall) slackAnswer { return slackAnswer{body: `{"ok":false,"error":"fatal_error"}`} })
	w.run("post", "--repo=h/o/C1", "my-message")
	if !strings.Contains(w.log(), "fatal_error") {
		t.Error("the log lacks the failure")
	}
	err := filepath.WalkDir(w.state, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		secretHere := strings.Contains(string(data), "good-T1") && entry.Name() != tokensFileName
		if secretHere || strings.Contains(string(data), "my-message") {
			t.Errorf("%s holds a token or a message", path)
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
}
