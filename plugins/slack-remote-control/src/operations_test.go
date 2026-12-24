package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// inC1 returns the body of a request about C1 as the person approved it.
func inC1(change func(*hubRequest)) string {
	record := recordOf("C1")
	request := hubRequest{Workspace: "T1", Channel: "C1", Approved: &record}
	change(&request)
	body, _ := json.Marshal(request)
	return string(body)
}

func endBody(text string) string {
	return inC1(func(r *hubRequest) { r.Op, r.ThreadTS, r.Text = opEnd, root, text })
}

// lastWords is a subscribe to the thread root with a `final`.
var lastWords = inC1(func(r *hubRequest) { r.Op, r.ThreadTS, r.Final = opSubscribe, root, &finalReply{"gone"} })

func (f *follower) leaves() {
	f.t.Helper()
	f.response.Body.Close()
	eventually(f.t, "the stream ends", func() bool { _, open := <-f.events; return !open })
}

func TestPostAndUpdatePassTheirArguments(t *testing.T) {
	t.Parallel()
	w := listening(t)
	const blocks = `[{"type":"divider"}]`
	response, body := w.request(nil, "POST", "/", version, inC1(func(r *hubRequest) {
		r.Op, r.Text, r.ThreadTS, r.Blocks = opPost, "a", root, json.RawMessage(blocks)
	}))
	posts := w.slack.made("chat.postMessage")
	if response.StatusCode != 200 || len(posts) != 1 || posts[0].thread != root || posts[0].blocks != blocks {
		t.Errorf("post answers %s and Slack got %v", body, posts)
	}
	update := inC1(func(r *hubRequest) { r.Op, r.Text, r.TS, r.Blocks = opUpdate, "b", "7.0", json.RawMessage(blocks) })
	response, body = w.request(nil, "POST", "/", version, update)
	if updates := w.slack.made("chat.update"); response.StatusCode != 200 || body != `{"channel":"C1","ts":"7.0"}` ||
		len(updates) != 1 || updates[0].ts != "7.0" || updates[0].text != "b" || updates[0].blocks != blocks || updates[0].thread != "" {
		t.Errorf("update answers %s and Slack got %v", body, updates)
	}

	w.slack.become("C1", renamed)
	response, body = w.request(nil, "POST", "/", version, update)
	wantCode(t, response, body, codeChannelChanged)
	if response, body := w.request(nil, "POST", "/", version, endBody("over")); response.StatusCode != 202 {
		t.Errorf("end answers %s", body)
	}
	time.Sleep(200 * time.Millisecond)
	if got := w.slack.made("chat.update"); len(got) != 1 || len(w.slack.made("chat.postMessage")) != 1 {
		t.Errorf("on a changed channel Slack got %v and %v", got, w.slack.made("chat.postMessage"))
	}
}

func TestEndAnswersBeforeSlack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set(hubWaitEnv, "1s")
	w.routed("T1", goodPair("T1"), "0", "C1")
	w.startHub()
	release := make(chan struct{})
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "conversations.info" {
			<-release
		}
		return slackAnswer{}
	})
	if response, body := w.request(nil, "POST", "/", version, endBody("over")); response.StatusCode != 202 || body != "{}" {
		t.Errorf("end answers %d %s", response.StatusCode, body)
	}
	if got := w.slack.made("chat.postMessage"); len(got) != 0 {
		t.Errorf("Slack got %v", got)
	}
	time.Sleep(1200 * time.Millisecond)
	if !w.hubRunning() {
		t.Error("a hub with an end to post exited")
	}
	close(release)
	if posts := w.notices(1); posts[0].text != "over" || posts[0].thread != root {
		t.Errorf("Slack got %v", posts)
	}
	eventually(t, "the idle hub exits", func() bool { return !w.hubRunning() })
}

func TestFinal(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		then  func(*world) // after the subscriber left
		posts int
	}{
		"nothing":             {func(*world) {}, 1},
		"another subscribe":   {func(w *world) { w.followBody(lastWords).open() }, 0},
		"an end without text": {func(w *world) { w.request(nil, "POST", "/", version, endBody("")) }, 0},
		"a restart":           {func(w *world) { w.request(nil, "POST", "/", version, `{"op":"restart"}`) }, 0},
		"a changed channel":   {func(w *world) { w.slack.become("C1", renamed) }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.set(finalWaitEnv, "700ms")
			w.set(hubWaitEnv, "1s")
			w.routed("T1", goodPair("T1"), "0", "C1")
			w.startHub()
			stream := w.followBody(lastWords).open()
			time.Sleep(1100 * time.Millisecond)
			stream.leaves()
			time.Sleep(200 * time.Millisecond)
			if got := w.slack.made("chat.postMessage"); len(got) != 0 || !w.hubRunning() {
				t.Errorf("before the wait was over Slack got %v", got)
			}
			test.then(w)
			time.Sleep(900 * time.Millisecond)
			if posts := w.notices(test.posts); test.posts == 1 && (posts[0].text != "gone" || posts[0].thread != root) {
				t.Errorf("Slack got %v", posts)
			}
		})
	}
}

func TestEndDropsTheFinal(t *testing.T) {
	t.Parallel()
	w := listening(t, finalWaitEnv, "200ms")
	stream, other := w.followBody(lastWords).open(), w.followBody(lastWords).open()
	stream.leaves()
	time.Sleep(400 * time.Millisecond)
	w.notices(0)
	w.request(nil, "POST", "/", version, endBody("over"))
	other.leaves()
	time.Sleep(400 * time.Millisecond)
	if posts := w.notices(1); posts[0].text != "over" {
		t.Errorf("Slack got %v", posts)
	}
}

func TestRestartDropsAnEnd(t *testing.T) {
	t.Parallel()
	w := listening(t)
	var limited atomic.Bool
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "conversations.info" {
			limited.Store(true)
			return slackAnswer{status: 429, retryAfter: "3600"}
		}
		return slackAnswer{}
	})
	w.request(nil, "POST", "/", version, endBody("over"))
	eventually(t, "the end meets a rate limit", limited.Load)
	w.request(nil, "POST", "/", version, `{"op":"restart"}`)
	eventually(t, "the hub exits", func() bool { return !w.hubRunning() })
	w.notices(0)
}

func TestInteractionsReachTheirThread(t *testing.T) {
	t.Parallel()
	w := listening(t)
	mine, elsewhere := w.follow("T1", "C1", "").open(), w.followBody(subscribeBody("T1", "C1", "99.000000", "")).open()
	about := func(thread string) string {
		return `{ "type": "block_actions", "channel": {"id":"C1"}, "message": {"thread_ts": "` + thread + `"}, "text": "a  b" }`
	}
	envelope := w.slack.interact("T1", about(root))
	got := <-mine.events
	if !strings.HasPrefix(got.id, "id: ") || !strings.HasSuffix(got.id, ":"+envelope+"\n") || got.event != "event: interactive\n" ||
		got.data != `data: {"type":"block_actions","channel":{"id":"C1"},"message":{"thread_ts":"`+root+`"},"text":"a  b"}`+"\n\n" {
		t.Errorf("the event is %q", got)
	}
	lost := w.slack.interact("T1", about("55.0"))
	eventually(t, "both are acknowledged", func() bool { return w.slack.acknowledged(envelope) && w.slack.acknowledged(lost) })
	mine.quiet()
	elsewhere.quiet()

	w.slack.become("C1", renamed)
	changed := w.slack.interact("T1", about(root))
	mine.pauses()
	eventually(t, "it is acknowledged", func() bool { return w.slack.acknowledged(changed) })
}

func TestDeliveryOutlastsAFailedCheck(t *testing.T) {
	t.Parallel()
	w := listening(t)
	stream := w.follow("T1", "C1", "").open()
	var failing atomic.Bool
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "conversations.info" && failing.CompareAndSwap(true, false) {
			return slackAnswer{body: `{"ok":false,"error":"internal_error"}`}
		}
		return slackAnswer{}
	})
	failing.Store(true)
	envelope := w.slack.interact("T1", `{"type":"block_actions","channel":{"id":"C1"},"message":{"thread_ts":"`+root+`"}}`)
	select {
	case got, open := <-stream.events:
		if !open || got.event != "event: interactive\n" || !strings.HasSuffix(got.id, ":"+envelope+"\n") {
			t.Errorf("the stream has %q, open %t", got, open)
		}
	case <-time.After(patience):
		t.Fatal("the click does not arrive")
	}
	failing.Store(true)
	w.slack.say("T1", "C1", numbered(1))
	stream.gets(numbered(1))
	stream.quiet()
	if failing.Load() {
		t.Error("no check failed")
	}
}

// holdCheck makes the next check of a channel wait until release is closed.
func (w *world) holdCheck() (held, release chan struct{}) {
	held, release = make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "conversations.info" && first.CompareAndSwap(false, true) {
			close(held)
			<-release
		}
		return slackAnswer{}
	})
	return held, release
}

// click has a person click in the thread root, and waits until the hub has
// acknowledged that.
func (w *world) click() (envelopeID string) {
	w.t.Helper()
	envelope := w.slack.interact("T1", `{"type":"block_actions","channel":{"id":"C1"},"message":{"thread_ts":"`+root+`"}}`)
	eventually(w.t, "the click is acknowledged", func() bool { return w.slack.acknowledged(envelope) })
	return envelope
}

// getsClick checks that the next event is the click of an envelope.
func (f *follower) getsClick(envelope string) {
	f.t.Helper()
	select {
	case got, open := <-f.events:
		if !open || got.event != "event: interactive\n" || !strings.HasSuffix(got.id, ":"+envelope+"\n") {
			f.t.Errorf("the stream has %q, open %t; want the click %s", got, open, envelope)
		}
	case <-time.After(patience):
		f.t.Fatalf("the click %s does not arrive", envelope)
	}
}

func TestClickArrivesBeforeItsStreamEnds(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*world){
		"a reconnect": func(w *world) { w.slack.sendAll("T1", `{"type":"disconnect","reason":"refresh_requested"}`) },
		"a restart":   func(w *world) { w.request(nil, "POST", "/", version, `{"op":"restart"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := listening(t)
			stream := w.follow("T1", "C1", "").open()
			old := w.slack.socketsOf("T1")[0]
			held, release := w.holdCheck()
			defer close(release)
			envelope := w.click()
			<-held
			end(w)
			eventually(t, "the connection drops", func() bool { return !slices.Contains(w.slack.socketsOf("T1"), old) })
			stream.getsClick(envelope)
			stream.ends()
		})
	}
}

func TestEveryClickArrivesBeforeARestart(t *testing.T) {
	t.Parallel()
	w := listening(t, slackTimeoutEnv, "2s")
	stream := w.follow("T1", "C1", "").open()
	held, release := w.holdCheck()
	defer close(release)
	var envelopes []string
	for range 4 {
		envelopes = append(envelopes, w.click())
	}
	<-held
	// One check for each click would take longer than all may take together.
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "conversations.info" {
			time.Sleep(700 * time.Millisecond)
		}
		return slackAnswer{}
	})
	w.request(nil, "POST", "/", version, `{"op":"restart"}`)
	for _, envelope := range envelopes {
		stream.getsClick(envelope)
	}
	stream.ends()
}

func TestClickReachesTheNextSubscriber(t *testing.T) {
	t.Parallel()
	w := listening(t)
	stream := w.followBody(lastWords).open()
	old := w.slack.socketsOf("T1")[0]
	w.slack.sendAll("T1", `{"type":"disconnect","reason":"refresh_requested"}`)
	stream.ends()
	eventually(t, "the hub reconnects", func() bool {
		return slices.ContainsFunc(w.slack.socketsOf("T1"), func(socket *websocket.Conn) bool { return socket != old })
	})
	between := w.click()
	stream = w.followBody(lastWords).open()
	stream.getsClick(between)

	held, release := w.holdCheck()
	defer close(release)
	unsent := w.click()
	<-held
	stream.leaves()
	stream = w.followBody(lastWords).open()
	// The first click was sent just before its client left.
	stream.getsClick(between)
	stream.getsClick(unsent)
	stream.quiet()

	// After an end the thread's session wants no click.
	w.request(nil, "POST", "/", version, endBody(""))
	stream.leaves()
	w.click()
	w.followBody(lastWords).open().quiet()
}

func TestClickOutlivesRefusedTokens(t *testing.T) {
	t.Parallel()
	w := listening(t)
	stream := w.followBody(lastWords).open()
	held, release := w.holdCheck()
	defer close(release)
	envelope := w.click()
	<-held
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "apps.connections.open" {
			return slackAnswer{body: `{"ok":false,"error":"invalid_auth"}`}
		}
		return slackAnswer{}
	})
	w.slack.socketsOf("T1")[0].CloseNow()
	stream.hears(eventLost)
	stream.ends()
	w.followBody(lastWords).fails(codeTokensRefused)
	w.slack.setAnswer(nil)
	stream = w.followBody(lastWords).open()
	stream.getsClick(envelope)
	stream.quiet()
}

// hubOver returns a hub that is not served, with an opening that has a session.
func hubOver(slack *slackStub, output io.Writer) (h *hub, first *opening) {
	h = newHub(nil, log.New(output, "", 0))
	h.slack.baseURL = slack.URL + "/api/"
	h.tokens = map[string]tokenPair{"T1": goodPair("T1")}
	first = opened(nil)
	h.setOpening("T1", first)
	return h, first
}

// opened returns an opening that has a session.
func opened(closed chan struct{}) *opening {
	next := newOpening(closed)
	next.session = newSession()
	close(next.done)
	return next
}

// clicked gives the hub a click in the thread root.
func (h *hub) clicked(t *testing.T, envelope string) {
	t.Helper()
	if err := h.deliverInteraction("T1", envelope, []byte(`{"channel":{"id":"C1"},"message":{"thread_ts":"`+root+`"}}`)); err != nil {
		t.Fatal(err)
	}
}

// subscribed subscribes to the thread root, and returns the answer and a channel that
// closes with its end.
func (h *hub) subscribed(ctx context.Context, t *testing.T) (answer *httptest.ResponseRecorder, ended chan struct{}) {
	t.Helper()
	record := recordOf("C1")
	request := &hubRequest{Op: opSubscribe, Workspace: "T1", Channel: "C1", Approved: &record, ThreadTS: root}
	answer, ended = httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(ended)
		if failure := h.subscribe(answer, ctx, request); failure != nil {
			t.Errorf("the subscribe fails: %v", failure)
		}
	}()
	eventually(t, "the hub has an open stream", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for sub := range h.subscriptions {
			sub.mu.Lock()
			defer sub.mu.Unlock()
			return sub.open
		}
		return false
	})
	return answer, ended
}

func TestClickBeforeTheEndOfTheSubscription(t *testing.T) {
	t.Parallel()
	h, _ := hubOver(newSlackStub(t), io.Discard)
	record := recordOf("C1")
	request := &hubRequest{Op: opSubscribe, Workspace: "T1", Channel: "C1", Approved: &record, ThreadTS: root}
	client, leave := context.WithCancel(context.Background())
	defer leave()
	answer := httptest.NewRecorder()
	s := &stream{w: answer, ended: client, request: request, pair: goodPair("T1"), sub: newSubscription(request, leave), sent: map[string]bool{}}
	h.register(s.sub)
	h.clicked(t, "e1")
	if _, done := h.unregister(client, s); done {
		t.Error("the subscription ends before its click is sent")
	}
	if changed := h.endSubscription(client, client, s); changed != nil || len(h.subscriptions) != 0 {
		t.Errorf("the channel became %v, and the hub has %v", changed, h.subscriptions)
	}
	if got := answer.Body.String(); strings.Count(got, "event: interactive") != 1 {
		t.Errorf("the stream has %q", got)
	}
}

func TestClickBeforeADrainBegins(t *testing.T) {
	t.Parallel()
	h, first := hubOver(newSlackStub(t), io.Discard)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	answer, ended := h.subscribed(ctx, t)
	// The hub refuses new work, but has not closed its connections yet.
	h.mu.Lock()
	h.draining = true
	h.mu.Unlock()
	closed := make(chan struct{})
	h.setOpening("T1", opened(closed))
	first.session.drop(errReconnect)
	time.Sleep(100 * time.Millisecond)
	h.clicked(t, "e1")
	h.drain()
	time.Sleep(100 * time.Millisecond)
	h.clicked(t, "e2")
	close(closed)
	<-ended
	if got := answer.Body.String(); strings.Count(got, "event: interactive") != 2 {
		t.Errorf("the stream has %q", got)
	}
}

func TestRefusedCheckEndsTheStreamBeforeADrop(t *testing.T) {
	t.Parallel()
	slack := newSlackStub(t)
	var checks atomic.Int32
	slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "conversations.info" && checks.Add(1) > 1 {
			return slackAnswer{body: `{"ok":false,"error":"not_in_channel"}`}
		}
		return slackAnswer{}
	})
	// The hub logs the refusal between the check and what it does next, so the
	// connection drops there.
	var h *hub
	var first *opening
	h, first = hubOver(slack, writerFunc(func(line []byte) (int, error) {
		if strings.Contains(string(line), "ended a stream") {
			h.setOpening("T1", opened(nil))
			first.session.drop(errors.New("the connection broke"))
		}
		return len(line), nil
	}))
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	answer, ended := h.subscribed(ctx, t)
	h.clicked(t, "e1")
	<-ended
	if got := answer.Body.String(); ctx.Err() != nil || got != "" {
		t.Errorf("after a refused check the stream has %q, %v", got, ctx.Err())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(data []byte) (int, error) { return f(data) }

func TestServedVersions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		setting, hub, client string
		served               bool
	}{
		{"", "1.5.2", "1.3.0", true},
		{"", "1.5.2", "1.2.9", false},
		{"older-clients: 0\n", "1.5.2", "1.4.9", false},
		{"older-clients: 0\n", "1.5.2", "1.5.0", true},
		{"older-clients: same-major\n", "1.50.0", "1.0.0", true},
		{"older-clients: same-major\n", "2.0.0", "1.9.0", false},
		{"older-clients: 99\n", "2.0.0", "1.9.0", false},
	} {
		w := newWorld(t)
		w.routed("T1", goodPair("T1"), "5m", "C1")
		w.config(test.setting + w.readConfig())
		w.set(versionEnv, test.hub)
		w.startHub()
		response, body := w.request(nil, "POST", "/", test.client, postBody("T1", "C1", "x"))
		if test.served {
			if response.StatusCode != 200 {
				t.Errorf("%v: the answer is %s", test, body)
			}
			continue
		}
		wantCode(t, response, body, codeProtocolMismatch)
		if got := response.Header.Get("Upgrade"); got != programName+"/"+test.hub {
			t.Errorf("%v: the Upgrade header is %q", test, got)
		}
		if response, body := w.request(nil, "POST", "/", test.hub, postBody("T1", "C1", "x")); response.StatusCode != 200 {
			t.Errorf("%v: after the refusal the hub answers %s", test, body)
		}
		if got := len(w.slack.made("chat.postMessage")); got != 1 {
			t.Errorf("%v: a request without a thread led to %d posts", test, got)
		}
	}
}

func TestUnservedVersionIsToldInItsThread(t *testing.T) {
	t.Parallel()
	suspended := func(client, hub, oldest string) string {
		return "This session runs slack-remote-control " + client + ", and the hub runs " + hub +
			". Remote work over Slack is suspended for this session until it runs slack-remote-control " + oldest + " or later."
	}
	for name, test := range map[string]struct {
		setting, hub, client, oldest string
		failure                      string // of the first two posts
		tries, silence               int
		changed                      bool
	}{
		"default":        {hub: "1.5.2", client: "1.2.0", oldest: "1.3.0", tries: 1},
		"same major":     {setting: "older-clients: same-major\n", hub: "2.5.2", client: "1.2.0", oldest: "2.0.0", tries: 1},
		"low minor":      {hub: "2.1.0", client: "1.2.0", oldest: "2.0.0", tries: 1},
		"temporary":      {hub: "1.5.2", client: "1.2.0", oldest: "1.3.0", failure: `{"ok":false,"error":"internal_error"}`, tries: 3},
		"no answer":      {hub: "1.5.2", client: "1.2.0", oldest: "1.3.0", silence: 2, tries: 3},
		"refused":        {hub: "1.5.2", client: "1.2.0", oldest: "1.3.0", failure: `{"ok":false,"error":"channel_not_found"}`, tries: 1},
		"other channel":  {hub: "1.5.2", client: "1.2.0", oldest: "1.3.0", changed: true},
		"exact boundary": {setting: "older-clients: 1\n", hub: "1.5.2", client: "1.3.9", oldest: "1.4.0", tries: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.routed("T1", goodPair("T1"), "5m", "C1")
			w.config(test.setting + w.readConfig())
			w.set(versionEnv, test.hub)
			w.set(slackTimeoutEnv, "500ms")
			w.startHub()
			if test.changed {
				w.slack.become("C1", renamed)
			}
			var tries atomic.Int32
			w.slack.setAnswer(func(call slackCall) slackAnswer {
				if call.method != "chat.postMessage" || tries.Add(1) > 2 {
					return slackAnswer{}
				}
				if test.silence > 0 {
					time.Sleep(700 * time.Millisecond)
				}
				return slackAnswer{body: test.failure}
			})
			want := suspended(test.client, test.hub, test.oldest)
			for range 2 {
				response, body := w.request(nil, "POST", "/", test.client, subscribeBody("T1", "C1", root, ""))
				if got := wantCode(t, response, body, codeProtocolMismatch); got != want {
					t.Errorf("the message is %q; want %q", got, want)
				}
			}
			for _, post := range w.notices(test.tries) {
				if post.text != want || post.thread != root || post.channel != "C1" {
					t.Errorf("the notice is %v", post)
				}
			}
			if test.tries == 1 && test.failure != "" && !strings.Contains(w.log(), "channel_not_found") {
				t.Errorf("the log is %s", w.log())
			}
			if !w.hubRunning() {
				t.Error("the hub exited")
			}
		})
	}
}

func TestLowestHubVersion(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1")
	path := filepath.Join(w.state, minHubVersionFileName)
	if err := os.WriteFile(path, []byte("1.4.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.set(versionEnv, "1.3.9")
	if status, stdout, stderr := w.run(hubSubcommand); status != 0 || stdout != "" || stderr != "" {
		t.Errorf("a hub below the lowest version exits %d, printing %q and %q", status, stdout, stderr)
	}
	waiting := w.start("post", "--repo=h/o/C1", "from the older")
	time.Sleep(300 * time.Millisecond)
	w.set(versionEnv, "1.4.0")
	w.startHub()
	if status, _, stderr := waiting.ended(t); status != 0 {
		t.Errorf("the older client's post fails: %s", stderr)
	}
	if data, _ := os.ReadFile(path); string(data) != "1.4.0\n" || w.hubsStarted() != 1 {
		t.Errorf("the file holds %q; %d hubs started", data, w.hubsStarted())
	}
}

func TestNewerClientReplacesTheHub(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1")
	w.set(versionEnv, "0.9.0")
	old := w.startHub()
	w.set(versionEnv, "0.10.0")
	w.post("C1", "x")
	old.ended(t)
	if data, _ := os.ReadFile(filepath.Join(w.state, minHubVersionFileName)); strings.TrimSpace(string(data)) != "0.10.0" {
		t.Errorf("the file holds %q", data)
	}
	if !strings.Contains(w.log(), "hub 0.10.0 started") || w.hubsStarted() != 2 || len(w.slack.made("chat.postMessage")) != 1 {
		t.Errorf("the log is %s", w.log())
	}
}
