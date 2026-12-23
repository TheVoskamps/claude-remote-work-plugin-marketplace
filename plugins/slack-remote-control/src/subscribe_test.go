package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const root = "100.000000"

func subscribeBody(workspace, channel, threadTS, after string) string {
	return subscribeAs(recordOf(channel), workspace, channel, threadTS, after)
}

func subscribeAs(record channelRecord, workspace, channel, threadTS, after string) string {
	body, _ := json.Marshal(hubRequest{
		Op: opSubscribe, Workspace: workspace, Channel: channel, Approved: &record, ThreadTS: threadTS, After: after,
	})
	return string(body)
}

type streamEvent struct{ id, event, data string }

// follower is a subscriber to one thread of a channel.
type follower struct {
	t        *testing.T
	answered chan struct{} // closed once response is set
	response *http.Response
	body     string // of a failure
	events   chan streamEvent
}

func (w *world) follow(workspace, channel, after string) *follower {
	w.t.Helper()
	return w.followBody(subscribeBody(workspace, channel, root, after))
}

func (w *world) followBody(body string) *follower {
	w.t.Helper()
	f := &follower{t: w.t, answered: make(chan struct{}), events: make(chan streamEvent, 100)}
	request, err := http.NewRequest("POST", "http://hub/", strings.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	request.Header.Set(protocolHeader, version)
	client := &http.Client{Transport: &http.Transport{DialContext: w.dial, DisableKeepAlives: true}}
	w.t.Cleanup(client.CloseIdleConnections)
	go func() {
		defer close(f.events)
		response, err := client.Do(request)
		if err != nil {
			w.t.Errorf("a subscribe gets no answer: %v", err)
			response = &http.Response{Body: http.NoBody}
		}
		defer response.Body.Close()
		if f.response = response; response.StatusCode != 200 {
			data, _ := io.ReadAll(response.Body)
			f.body = string(data)
			close(f.answered)
			return
		}
		close(f.answered)
		lines := bufio.NewReader(response.Body)
		for {
			var event streamEvent
			for line := ""; line != "\n"; {
				if line, err = lines.ReadString('\n'); err != nil {
					return
				}
				switch {
				case strings.HasPrefix(line, "id: "):
					event.id = line
				case strings.HasPrefix(line, "event: "):
					event.event = line
				default:
					event.data += line
				}
			}
			f.events <- event
		}
	}()
	return f
}

// open waits for the subscribe's 200.
func (f *follower) open() *follower {
	f.t.Helper()
	select {
	case <-f.answered:
	case <-time.After(patience):
		f.t.Fatal("a subscribe is not answered")
	}
	if f.response.StatusCode != 200 || f.response.Header.Get("Content-Type") != "text/event-stream" {
		f.t.Fatalf("a subscribe gets %d %s %s", f.response.StatusCode, f.response.Header.Get("Content-Type"), f.body)
	}
	return f
}

func (f *follower) fails(code string) string {
	f.t.Helper()
	select {
	case <-f.answered:
	case <-time.After(patience):
		f.t.Fatal("a subscribe is not answered")
	}
	return wantCode(f.t, f.response, f.body, code)
}

func (f *follower) waits(during time.Duration) {
	f.t.Helper()
	select {
	case <-f.answered:
		f.t.Fatalf("the subscribe is answered %d %s", f.response.StatusCode, f.body)
	case <-time.After(during):
	}
}

// gets checks that the next events carry the messages, which have their `ts`.
func (f *follower) gets(messages ...string) {
	f.t.Helper()
	for _, message := range messages {
		select {
		case got, open := <-f.events:
			if !open {
				f.t.Fatalf("the stream ended before %.200s", message)
			}
			var want struct{ TS string }
			_ = json.Unmarshal([]byte(message), &want)
			if !regexp.MustCompile(`^id: [^:\s]+:`+regexp.QuoteMeta(want.TS)+"\n$").MatchString(got.id) || got.event != "event: message\n" {
				f.t.Errorf("the event is %q %q; want ts %s", got.id, got.event, want.TS)
			}
			// Only the stub's own spacing outside strings may differ.
			if !sameJSON(got.data, "data: "+message+"\n\n") {
				f.t.Errorf("the data is %.300q; want %.300q", got.data, message)
			}
		case <-time.After(patience):
			f.t.Fatalf("no event for %.200s", message)
		}
	}
}

func sameJSON(a, b string) bool {
	strip := func(text string) string { return strings.ReplaceAll(text, " ", "") }
	return strip(a) == strip(b)
}

// hears checks that the next event is one without an id, of the name given.
func (f *follower) hears(name string) {
	f.t.Helper()
	select {
	case got, open := <-f.events:
		if !open || got != (streamEvent{"", "event: " + name + "\n", "data: {}\n\n"}) {
			f.t.Fatalf("the stream has %q, open %t; want %s", got, open, name)
		}
	case <-time.After(patience):
		f.t.Fatalf("the stream has no %s", name)
	}
}

// quiet checks that the stream is open and has no further event.
func (f *follower) quiet() {
	f.t.Helper()
	select {
	case got, open := <-f.events:
		f.t.Errorf("the stream has %q, open %t", got, open)
	case <-time.After(150 * time.Millisecond):
	}
}

func (f *follower) ends() {
	f.t.Helper()
	select {
	case got, open := <-f.events:
		if open {
			f.t.Errorf("the stream has %q", got)
		}
	case <-time.After(patience):
		f.t.Fatal("the stream does not end")
	}
}

// listening returns a world with a hub and pairs for T1 and T2.
func listening(t *testing.T, settings ...string) *world {
	t.Helper()
	w := newWorld(t)
	for i := 0; i < len(settings); i += 2 {
		w.set(settings[i], settings[i+1])
	}
	w.routed("T2", goodPair("T2"), "5m", "C2")
	w.routed("T1", goodPair("T1"), "5m", "C1")
	w.startHub()
	return w
}

func numbered(n int) string {
	return reply("C1", root, fmt.Sprintf("10%d.000000", n), fmt.Sprintf("reply %d", n))
}

func TestHistoryThenLiveReplies(t *testing.T) {
	t.Parallel()
	w := listening(t)
	if made := w.slack.made("apps.connections.open"); len(made) != 0 {
		t.Errorf("the hub connected before the first subscribe: %v", made)
	}
	for n := 1; n <= 5; n++ {
		w.slack.say("T1", "C1", numbered(n))
	}
	w.slack.say("T1", "C1", reply("C1", "99.000000", "103.500000", "another thread"))
	all, later := w.follow("T1", "C1", "").open(), w.follow("T1", "C1", "103.000000").open()
	all.gets(numbered(1), numbered(2), numbered(3), numbered(4), numbered(5))
	later.gets(numbered(4), numbered(5))

	w.slack.say("T1", "C1", numbered(6))
	w.slack.deliver("T1", numbered(6))
	w.slack.deliver("T1", numbered(2))
	w.slack.say("T1", "C1", reply("C1", "99.000000", "106.500000", "another thread"))
	w.slack.say("T1", "C1", reply("C9", root, "106.600000", "another channel"))
	w.slack.say("T1", "C1", numbered(8))
	w.slack.say("T1", "C1", numbered(7))
	all.gets(numbered(6), numbered(8), numbered(7))
	later.gets(numbered(6), numbered(8), numbered(7))
	all.quiet()
	later.quiet()
	w.follow("T1", "C1", "108.000000").open().quiet()

	again := w.follow("T1", "C1", "108.000000").open()
	w.slack.deliver("T1", numbered(8))
	w.slack.deliver("T1", numbered(5))
	again.quiet()
	eventually(t, "every envelope is acknowledged", func() bool {
		w.slack.mu.Lock()
		defer w.slack.mu.Unlock()
		// The first 6 messages had no connection to go over.
		return len(w.slack.acks) == w.slack.sent-6
	})
	if got := len(w.slack.made("apps.connections.open")); got != 1 {
		t.Errorf("the hub opened %d connections", got)
	}
}

func TestOnlyPeoplesRepliesArePushed(t *testing.T) {
	t.Parallel()
	w := listening(t)
	messages := []string{
		reply("C1", root, "101.000000", "file", `, "subtype": "file_share"`),
		reply("C1", root, "102.000000", "edit", `, "subtype": "message_changed"`),
		reply("C1", root, "103.000000", "deletion", `, "subtype": "message_deleted"`),
		reply("C1", root, "104.000000", "bot", `, "bot_id": "B1"`),
		reply("C1", root, "105.000000", "old bot", `, "subtype": "bot_message", "bot_id": "B1"`),
		reply("C1", root, "106.000000", "bot's file", `, "subtype": "file_share", "bot_id": "B1"`),
		reply("C1", root, "107.000000", "broadcast", `, "subtype": "thread_broadcast"`),
		reply("C1", root, root, "the root"),
	}
	live := w.follow("T1", "C1", "").open()
	for _, message := range messages {
		w.slack.say("T1", "C1", message)
	}
	history := w.follow("T1", "C1", "").open()
	for _, f := range []*follower{live, history} {
		f.gets(messages[0], messages[6])
		f.quiet()
	}
}

func TestDropReachesOneWorkspacesStreams(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		drop func(*world)
		asks bool // Slack wants a new connection
	}{
		"refresh":  {func(w *world) { w.slack.sendAll("T1", `{"type":"disconnect","reason":"refresh_requested"}`) }, true},
		"warning":  {func(w *world) { w.slack.sendAll("T1", `{"type":"disconnect","reason":"warning"}`) }, true},
		"disabled": {func(w *world) { w.slack.sendAll("T1", `{"type":"disconnect","reason":"link_disabled"}`) }, false},
		"broken":   {func(w *world) { w.slack.socketsOf("T1")[0].CloseNow() }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := listening(t)
			one, two, other := w.follow("T1", "C1", "").open(), w.follow("T1", "C9", "").open(), w.follow("T2", "C2", "").open()
			old := w.slack.socketsOf("T1")[0]
			w.slack.change(func() { w.slack.noHello = true })
			test.drop(w)
			if test.asks {
				one.ends()
				two.ends()
			} else {
				one.hears(eventLost)
				two.hears(eventLost)
			}

			// The connection is open again, but has no hello yet.
			w.slack.change(func() { w.slack.messages["C1"] = append(w.slack.messages["C1"], numbered(1)) })
			again := w.follow("T1", "C1", "")
			eventually(t, "the hub reconnects", func() bool {
				open := w.slack.socketsOf("T1")
				return len(open) == 1 && open[0] != old
			})
			again.waits(200 * time.Millisecond)
			w.slack.sendAll("T1", `{"type":"hello"}`)
			again.open().gets(numbered(1))
			again.quiet()
			if !test.asks {
				one.hears(eventReestablished)
				two.hears(eventReestablished)
				one.gets(numbered(1))
				w.slack.say("T1", "C1", numbered(2))
				one.gets(numbered(2))
				one.quiet()
				two.quiet()
			}
			if got := len(w.slack.made("chat.postMessage")); got != 0 {
				t.Errorf("the drop caused %d posts", got)
			}
			w.slack.say("T2", "C2", reply("C2", root, "101.000000", "x"))
			other.gets(reply("C2", root, "101.000000", "x"))
		})
	}
}

func TestUnansweredPingDropsTheConnection(t *testing.T) {
	t.Parallel()
	w := listening(t, pingIntervalEnv, "200ms", pingTimeoutEnv, "300ms")
	stream := w.follow("T1", "C1", "").open()
	time.Sleep(700 * time.Millisecond)
	stream.quiet()
	w.slack.change(func() { w.slack.noPong = true })
	stream.hears(eventLost)
	w.slack.change(func() { w.slack.noPong = false })
	w.slack.say("T1", "C1", numbered(1))
	for {
		// A connection made while pings still got no answer drops too.
		stream.hears(eventReestablished)
		if got := <-stream.events; got.event != "event: "+eventLost+"\n" {
			if got.event != "event: message\n" {
				t.Errorf("the stream has %q", got)
			}
			break
		}
	}
}

func TestTemporaryFailures(t *testing.T) {
	t.Parallel()
	failures := map[string]slackAnswer{
		"not JSON": {status: 502, body: "<html>"},
		"silence":  {},
		"a limit":  {status: 429, retryAfter: "1"},
	}
	for _, reason := range []string{
		"internal_error", "fatal_error", "service_unavailable", "ratelimited", "team_added_to_org", "external_channel_migrating",
	} {
		failures[reason] = slackAnswer{body: `{"ok":false,"error":"` + reason + `"}`}
	}
	for name, failure := range failures {
		for _, method := range []string{"apps.connections.open", "conversations.replies", "conversations.info"} {
			t.Run(name+" "+method, func(t *testing.T) {
				t.Parallel()
				w := listening(t, slackTimeoutEnv, "500ms")
				var healthy atomic.Bool
				w.slack.setAnswer(func(call slackCall) slackAnswer {
					if call.method != method || healthy.Load() {
						return slackAnswer{}
					}
					if name == "silence" {
						time.Sleep(600 * time.Millisecond)
					}
					return failure
				})
				w.slack.say("T1", "C1", numbered(1))
				started := time.Now()
				stream := w.follow("T1", "C1", "")
				eventually(t, "the call is repeated", func() bool { return len(w.slack.made(method)) >= 3 })
				stream.waits(0)
				if waited := time.Since(started); name == "a limit" && waited < 2*time.Second {
					t.Errorf("two repeats took %s", waited)
				}
				w.slack.say("T1", "C1", numbered(2))
				healthy.Store(true)
				stream.open().gets(numbered(1), numbered(2))
				stream.quiet()
			})
		}
	}
}

func TestRefusalEndsTheWaitAndTheTries(t *testing.T) {
	t.Parallel()
	w := listening(t)
	var reason atomic.Value
	reason.Store("internal_error")
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "apps.connections.open" && reason.Load() != "" {
			return slackAnswer{body: fmt.Sprintf(`{"ok":false,"error":%q}`, reason.Load())}
		}
		return slackAnswer{}
	})
	waiting := w.follow("T1", "C1", "")
	eventually(t, "the hub tries again", func() bool { return len(w.slack.made("apps.connections.open")) > 1 })
	reason.Store("not_allowed_token_type")
	if says := waiting.fails(codeTokensRefused); !strings.Contains(says, "not_allowed_token_type") {
		t.Errorf("the message is %q", says)
	}
	tries := len(w.slack.made("apps.connections.open"))
	time.Sleep(300 * time.Millisecond)
	if got := len(w.slack.made("apps.connections.open")); got != tries {
		t.Errorf("the hub made %d tries after the refusal", got-tries)
	}

	reason.Store("")
	stream := w.follow("T1", "C1", "").open()
	// A refusal while the hub reconnects ends the tries too.
	reason.Store("invalid_auth")
	w.slack.sendAll("T1", `{"type":"disconnect"}`)
	stream.ends()
	w.follow("T1", "C1", "").fails(codeTokensRefused)
}

func TestRefusedHistory(t *testing.T) {
	t.Parallel()
	w := listening(t)
	for reason, code := range map[string]string{
		"not_in_channel": codeSlackError, "thread_not_found": codeSlackError, "token_revoked": codeTokensRefused,
		"not_allowed_token_type": codeTokensRefused, "missing_scope": codeTokensRefused, "team_access_not_granted": codeTokensRefused,
		"no_permission": codeTokensRefused, "two_factor_setup_required": codeTokensRefused,
		"accesslimited": codeSlackError, "org_login_required": codeSlackError, "access_denied": codeSlackError,
		"channel_not_found": codeSlackError,
	} {
		for _, method := range []string{"conversations.replies", "conversations.info"} {
			w.slack.setAnswer(func(call slackCall) slackAnswer {
				if call.method == method {
					return slackAnswer{body: `{"ok":false,"error":"` + reason + `"}`}
				}
				return slackAnswer{}
			})
			if says := w.follow("T1", "C1", "").fails(code); !strings.Contains(says, reason) {
				t.Errorf("the message is %q; want it to say %s", says, reason)
			}
		}
	}
}

// holdHistory makes Slack read the thread root at the first
// conversations.replies call and answer only once release is closed.
func (w *world) holdHistory() (held, release chan struct{}) {
	held, release = make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "conversations.replies" && first.CompareAndSwap(false, true) {
			page := plainJSON(w.slack.page(call.channel, root, ""))
			close(held)
			<-release
			return slackAnswer{body: page}
		}
		return slackAnswer{}
	})
	return held, release
}

func TestReplyDuringTheHistory(t *testing.T) {
	t.Parallel()
	for _, drops := range []bool{false, true} {
		w := listening(t)
		w.slack.say("T1", "C1", numbered(1))
		held, release := w.holdHistory()
		stream := w.follow("T1", "C1", "")
		<-held
		if drops {
			// The held page lacks this reply, and no event brings it.
			w.slack.change(func() { w.slack.messages["C1"] = append(w.slack.messages["C1"], numbered(2)) })
			w.slack.sendAll("T1", `{"type":"disconnect"}`)
			// A drop that the hub sees only after its answer ends the stream.
			eventually(t, "the hub reads the thread again", func() bool { return len(w.slack.made("conversations.replies")) > 1 })
		} else {
			w.slack.say("T1", "C1", numbered(2))
			w.slack.deliver("T1", numbered(1))
			eventually(t, "the events are acknowledged", func() bool {
				w.slack.mu.Lock()
				defer w.slack.mu.Unlock()
				return len(w.slack.acks) == 2
			})
		}
		close(release)
		stream.open().gets(numbered(1), numbered(2))
		stream.quiet()
	}
}

func TestLargeEnvelope(t *testing.T) {
	t.Parallel()
	w := listening(t)
	stream := w.follow("T1", "C1", "").open()
	large := reply("C1", root, "101.000000", strings.Repeat("x", 1<<20))
	w.slack.say("T1", "C1", large)
	w.slack.say("T1", "C1", numbered(2))
	stream.gets(large, numbered(2))
	eventually(t, "both are acknowledged", func() bool {
		w.slack.mu.Lock()
		defer w.slack.mu.Unlock()
		return slices.Equal(w.slack.acks, []string{"envelope-1", "envelope-2"})
	})
	if got := len(w.slack.made("apps.connections.open")); got != 1 {
		t.Errorf("the hub opened %d connections", got)
	}
}

func TestRestartEndsStreamsAndWaits(t *testing.T) {
	t.Parallel()
	w := listening(t)
	stream := w.follow("T1", "C1", "").open()
	sending, release := make(chan struct{}), make(chan struct{})
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		switch {
		case call.text == "held":
			close(sending)
			<-release
		case call.channel == "C9":
			return slackAnswer{body: `{"ok":false,"error":"internal_error"}`}
		}
		return slackAnswer{}
	})
	waiting := w.follow("T1", "C9", "")
	eventually(t, "the history fails", func() bool { return len(w.slack.made("conversations.replies")) > 2 })
	// A last post keeps the drained hub alive.
	post := w.start("post", "--repo=h/o/C1", "held")
	<-sending
	if response, body := w.request(nil, "POST", "/", version, `{"op":"restart"}`); response.StatusCode != 200 {
		t.Errorf("restart answers %s", body)
	}
	waiting.fails(codeSendAgain)
	stream.ends()
	eventually(t, "the Slack connection closes", func() bool { return len(w.slack.socketsOf("T1")) == 0 })
	if !w.hubRunning() {
		t.Error("the hub was gone before its last post")
	}
	close(release)
	post.ended(t)
	eventually(t, "the hub exits", func() bool { return !w.hubRunning() })
}

func TestStuckClientCannotHoldUpADrain(t *testing.T) {
	t.Parallel()
	w := listening(t)
	connection := w.queueBody(subscribeBody("T1", "C1", root, ""))
	defer connection.Close()
	eventually(t, "the hub reads the thread", func() bool { return len(w.slack.made("conversations.replies")) == 1 })
	for n := range 4 {
		w.slack.say("T1", "C1", reply("C1", root, fmt.Sprintf("10%d.000000", n), strings.Repeat("x", 1<<20)))
	}
	w.request(nil, "POST", "/", version, `{"op":"restart"}`)
	eventually(t, "the hub exits", func() bool { return !w.hubRunning() })
}

func TestOpenStreamIsNoIdleTime(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "500ms", "C1")
	w.startHub()
	stream := w.follow("T1", "C1", "").open()
	time.Sleep(time.Second)
	stream.quiet()
	err := filepath.WalkDir(w.state, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if strings.Contains(string(data), root) || strings.Contains(string(data), "ticket=") {
			t.Errorf("%s holds a subscription or a connection's URL", path)
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
	stream.response.Body.Close()
	eventually(t, "the stream ends", func() bool { _, open := <-stream.events; return !open })
	if len(w.slack.socketsOf("T1")) != 1 {
		t.Error("the Slack connection closed with the last stream")
	}
	eventually(t, "the idle hub exits", func() bool { return !w.hubRunning() })
}

// testing starts `test` and returns it with the ts of the message it posts.
func (w *world) testing() (*process, string) {
	w.t.Helper()
	p := w.start("test", "--repo=h/o/C1")
	eventually(w.t, "the test subscribes", func() bool { return len(w.slack.made("conversations.replies")) > 0 })
	w.slack.mu.Lock()
	defer w.slack.mu.Unlock()
	for i, call := range w.slack.calls {
		if call.method == "chat.postMessage" {
			if call.channel != "C1" || call.text != "slack-remote-control test: reply to this message in its thread." {
				w.t.Errorf("the test posts %q to %s", call.text, call.channel)
			}
			return p, fmt.Sprintf("%d.0", i+1)
		}
	}
	w.t.Fatal("the test posted nothing")
	return nil, ""
}

func (w *world) wantReply(p *process, text string) {
	w.t.Helper()
	if status, stdout, stderr := p.ended(w.t); status != 0 || stdout != text+"\n" || stderr != "" {
		w.t.Errorf("test exits %d, printing %q and %q", status, stdout, stderr)
	}
}

func TestTestPrintsTheFirstReply(t *testing.T) {
	t.Parallel()
	for name, interrupt := range map[string]func(w *world){
		"nothing": func(*world) {},
		"refresh": func(w *world) {
			w.slack.sendAll("T1", `{"type":"disconnect","reason":"refresh_requested"}`)
		},
		"restart": func(w *world) { w.request(nil, "POST", "/", version, `{"op":"restart"}`) },
		"kill": func(w *world) {
			if err := syscall.Kill(w.hubPID(), syscall.SIGKILL); err != nil {
				w.t.Error(err)
			}
		},
	} {
		for _, answered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s answered %t", name, answered), func(t *testing.T) {
				t.Parallel()
				w := newWorld(t)
				w.set(hubWaitEnv, "3s")
				w.routed("T1", goodPair("T1"), "5m", "C1")
				var held, release chan struct{}
				if !answered {
					held, release = w.holdHistory()
				}
				p, ts := w.testing()
				if answered {
					// The reply comes after the time a hub has to take a request.
					time.Sleep(3500 * time.Millisecond)
				} else {
					<-held
				}
				interrupt(w)
				w.slack.say("T1", "C1", reply("C1", ts, "900.000000", "a bot", `, "bot_id": "B1"`))
				w.slack.say("T1", "C1", reply("C1", ts, "901.000000", "hello"))
				if !answered {
					close(release)
				}
				w.wantReply(p, "hello")
				files, _ := os.ReadDir(w.state)
				for _, file := range files {
					if !slices.Contains([]string{tokensFileName, tokensLockName, socketFileName, hubLockName, hubLogName}, file.Name()) {
						t.Errorf("test left %s", file.Name())
					}
				}
			})
		}
	}
}

func TestTestFails(t *testing.T) {
	t.Parallel()
	for method, reason := range map[string]string{
		"chat.postMessage": "channel_not_found", "conversations.replies": "missing_scope", "auth.test": "invalid_auth",
	} {
		w := newWorld(t)
		w.routed("T1", goodPair("T1"), "5m", "C1")
		w.slack.setAnswer(func(call slackCall) slackAnswer {
			if call.method == method {
				return slackAnswer{body: `{"ok":false,"error":"` + reason + `"}`}
			}
			return slackAnswer{}
		})
		if status, stdout, stderr := w.run("test", "--repo=h/o/C1"); status != 1 || stdout != "" || !strings.Contains(stderr, reason) {
			t.Errorf("test exits %d, printing %q and %q", status, stdout, stderr)
		}
	}

	w := newWorld(t)
	w.set(hubWaitEnv, "600ms")
	w.routed("T1", goodPair("T1"), "5m", "C1")
	p, _ := w.testing()
	if err := os.Chmod(filepath.Join(w.state, tokensFileName), 0o644); err != nil {
		t.Fatal(err)
	}
	syscall.Kill(w.hubPID(), syscall.SIGKILL)
	if status, _, stderr := p.ended(t); status != 1 || !strings.Contains(stderr, "0644") {
		t.Errorf("without a hub test exits %d with %q", status, stderr)
	}
}

func TestNewTokensReachTheNextSubscribe(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1")
	p, ts := w.testing()
	stream := w.follow("T1", "C1", "").open()
	command, _, address := w.openForm()
	save(t, address, "xoxb-good2-T1", "xapp-good2-T1")
	if err := command.Wait(); err != nil {
		t.Errorf("tokens fails: %v", err)
	}
	stream.ends()
	eventually(t, "the test subscribes again", func() bool {
		made := w.slack.made("conversations.replies")
		return made[len(made)-1].token == "xoxb-good2-T1"
	})
	if opened := w.slack.made("apps.connections.open"); opened[len(opened)-1].token != "xapp-good2-T1" {
		t.Errorf("the next hub connects with %s", opened[len(opened)-1].token)
	}
	if got := len(w.slack.socketsOf("T1")); got != 1 || w.hubsStarted() != 2 {
		t.Errorf("%d connections are open and %d hubs started", got, w.hubsStarted())
	}
	w.slack.say("T1", "C1", reply("C1", ts, "901.000000", "hello"))
	w.wantReply(p, "hello")
}
