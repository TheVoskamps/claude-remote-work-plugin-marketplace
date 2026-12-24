package main

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// renamed is C1 after a change of its name.
var renamed = stubChannel{name: "rw-old", isPrivate: true}

const renamedNotice = "Paused: this channel was renamed from `C1` to `rw-old`. Waiting for a yes or no at the session's terminal."

// pauses checks that the stream's next event says that the channel changed, and
// that the stream then ends.
func (f *follower) pauses(says ...string) {
	f.t.Helper()
	select {
	case got, open := <-f.events:
		var failure map[string]string
		_ = json.Unmarshal([]byte(strings.TrimPrefix(got.data, "data: ")), &failure)
		if !open || got.event != "event: channel-changed\n" || failure["code"] != codeChannelChanged || len(failure) != 2 {
			f.t.Fatalf("the stream has %q, open %t", got, open)
		}
		for _, want := range append(says, "C1", "approval dialog") {
			if !strings.Contains(failure["message"], want) {
				f.t.Errorf("the event says %q; want it to say %q", failure["message"], want)
			}
		}
	case <-time.After(patience):
		f.t.Fatal("the stream does not end")
	}
	f.ends()
}

// notices returns the posts made in any thread, waiting until there are want.
func (w *world) notices(want int) []slackCall {
	w.t.Helper()
	var posts []slackCall
	eventually(w.t, "the notices are posted", func() bool {
		posts = nil
		for _, call := range w.slack.made("chat.postMessage") {
			if call.thread != "" {
				posts = append(posts, call)
			}
		}
		return len(posts) >= want
	})
	time.Sleep(100 * time.Millisecond)
	if got := len(w.slack.made("chat.postMessage")); len(posts) != want || got < want {
		w.t.Errorf("Slack got the notices %v; want %d", posts, want)
	}
	return posts
}

func TestEveryChangeStopsTheChannel(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		approved string // the visibility
		is       stubChannel
		says     []string
		notice   string
	}{
		"rename":             {"private", renamed, []string{"`C1`", "`rw-old`"}, "renamed from `C1` to `rw-old`"},
		"public":             {"private", stubChannel{name: "C1"}, []string{"`private`", "`public`"}, "made public"},
		"private":            {"public", stubChannel{name: "C1", isPrivate: true}, []string{"`public`", "`private`"}, "made private"},
		"external":           {"private", stubChannel{"C1", true, true, false}, []string{"`private external-shared`"}, "shared with another organization"},
		"org":                {"public", stubChannel{"C1", false, false, true}, []string{"`public org-shared`"}, "shared within the organization"},
		"no longer external": {"private external-shared", stubChannel{name: "C1", isPrivate: true}, []string{"`private`"}, "unshared from other organizations"},
		"no longer org":      {"private org-shared", stubChannel{name: "C1", isPrivate: true}, []string{"`private`"}, "unshared within the organization"},
		"several": {"private org-shared", stubChannel{"new", false, true, false}, []string{"`C1`", "`new`", "`private org-shared`", "`public external-shared`"},
			"renamed from `C1` to `new` and made public and shared with another organization and unshared within the organization"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := listening(t)
			record := channelRecord{"C1", test.approved, "1970-01-01T00:00:00Z"}
			w.slack.become("C1", stubChannel{
				"C1", strings.HasPrefix(test.approved, "private"), strings.Contains(test.approved, "external"), strings.Contains(test.approved, "org"),
			})
			body, _ := json.Marshal(hubRequest{Op: opPost, Workspace: "T1", Channel: "C1", Approved: &record, Text: "secret"})
			if response, answer := w.request(nil, "POST", "/", version, string(body)); response.StatusCode != 200 {
				t.Fatalf("before the change a post gets %s", answer)
			}
			stream := w.followBody(subscribeAs(record, "T1", "C1", root, "")).open()
			w.slack.say("T1", "C1", numbered(1))
			stream.gets(numbered(1))

			w.slack.become("C1", test.is)
			response, answer := w.request(nil, "POST", "/", version, string(body))
			says := wantCode(t, response, answer, codeChannelChanged)
			if response.StatusCode != 409 {
				t.Errorf("the status is %d", response.StatusCode)
			}
			for _, want := range append(test.says, "C1", "ask Claude to open the approval dialog") {
				if !strings.Contains(says, want) {
					t.Errorf("the message is %q; want it to say %q", says, want)
				}
			}
			stream.pauses(test.says...)
			if posts := w.notices(1); posts[0].channel != "C1" || posts[0].thread != root ||
				posts[0].text != "Paused: this channel was "+test.notice+". Waiting for a yes or no at the session's terminal." {
				t.Errorf("the notice is %v", posts[0])
			}
			w.followBody(subscribeAs(record, "T1", "C1", root, "")).fails(codeChannelChanged)
			if got := strings.Count(w.slack.texts(), "secret"); got != 1 {
				t.Errorf("Slack got the text %d times", got)
			}
		})
	}
}

func TestAReplyFindsTheChange(t *testing.T) {
	t.Parallel()
	w := listening(t)
	one, two, other := w.follow("T1", "C1", "").open(), w.follow("T1", "C1", "").open(), w.follow("T1", "C9", "").open()
	elsewhere := w.followBody(subscribeBody("T1", "C1", "99.000000", "")).open()
	now := channelRecord{"rw-old", "private", "1970-01-01T00:00:00Z"}
	w.slack.become("C1", renamed)
	current := w.followBody(subscribeAs(now, "T1", "C1", root, "")).open()
	w.slack.say("T1", "C1", numbered(1))
	one.pauses()
	two.pauses()
	elsewhere.pauses()
	current.gets(numbered(1))
	other.quiet()
	threads := map[string]int{}
	for _, post := range w.notices(2) {
		threads[post.thread]++
		if post.text != renamedNotice {
			t.Errorf("the notice is %q", post.text)
		}
	}
	if threads[root] != 1 || threads["99.000000"] != 1 {
		t.Errorf("the threads got %v", threads)
	}
	w.slack.say("T1", "C9", reply("C9", root, "102.000000", "x"))
	other.gets(reply("C9", root, "102.000000", "x"))
}

func TestNoStreamNoNotice(t *testing.T) {
	t.Parallel()
	w := listening(t)
	w.slack.become("C1", renamed)
	w.follow("T1", "C1", "").fails(codeChannelChanged)
	status, _, stderr := w.run("post", "--repo=h/o/C1", "secret")
	if status != 1 || !strings.Contains(stderr, "rw-old") || !strings.Contains(stderr, "approval dialog") {
		t.Errorf("post exits %d with %q", status, stderr)
	}
	// The channel that takes the name is not the approved one.
	w.slack.become("C5", stubChannel{name: "C1", isPrivate: true})
	w.run("post", "--repo=h/o/C1", "secret")
	time.Sleep(100 * time.Millisecond)
	if got := w.slack.made("chat.postMessage"); len(got) != 0 {
		t.Errorf("Slack got %v", got)
	}
}

func TestEverySendHasItsOwnCheck(t *testing.T) {
	t.Parallel()
	w := listening(t)
	stream := w.follow("T1", "C1", "").open()
	w.post("C1", "a")
	w.post("C1", "b")
	for n := 1; n <= 3; n++ {
		w.slack.say("T1", "C1", numbered(n))
	}
	stream.gets(numbered(1), numbered(2), numbered(3))
	if got := len(w.slack.made("conversations.info")); got != 6 {
		t.Errorf("the hub made %d checks", got)
	}
}

func TestCheckAgainAfterARateLimit(t *testing.T) {
	t.Parallel()
	w := listening(t)
	var limited sync.Once
	w.slack.setAnswer(func(call slackCall) (answer slackAnswer) {
		if call.text == "secret" {
			limited.Do(func() { answer = slackAnswer{status: 429, retryAfter: "1"} })
			w.slack.become("C1", renamed)
		}
		return answer
	})
	if status, _, stderr := w.run("post", "--repo=h/o/C1", "secret"); status != 1 || !strings.Contains(stderr, "rw-old") {
		t.Errorf("post exits %d with %q", status, stderr)
	}
	if got := len(w.slack.made("chat.postMessage")); got != 1 {
		t.Errorf("Slack got %d posts", got)
	}
}

func TestFailedChecks(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		failure slackAnswer
		waits   time.Duration // before the hub checks again for a stream; 0 when it does not
		code    string        // of a post; empty when the hub checks again for it
	}{
		"refused":     {slackAnswer{body: `{"ok":false,"error":"channel_not_found"}`}, 0, codeSlackError},
		"temporary":   {slackAnswer{body: `{"ok":false,"error":"external_channel_migrating"}`}, 20 * time.Millisecond, codeSlackError},
		"unanswered":  {slackAnswer{status: 500, body: "<html>"}, 20 * time.Millisecond, codeSlackUnreachable},
		"rate limits": {slackAnswer{status: 429, retryAfter: "1"}, time.Second, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := listening(t)
			stream := w.follow("T1", "C1", "").open()
			var failures atomic.Int32
			fail := func(times int32) {
				failures.Store(times)
				w.slack.setAnswer(func(call slackCall) slackAnswer {
					if call.method == "conversations.info" && failures.Add(-1) >= 0 {
						return test.failure
					}
					return slackAnswer{}
				})
			}
			fail(1)
			started := time.Now()
			w.slack.say("T1", "C1", numbered(1))
			if test.waits > 0 {
				stream.gets(numbered(1))
				if waited := time.Since(started); waited < test.waits {
					t.Errorf("the reply came after %s", waited)
				}
			} else {
				stream.ends()
				w.follow("T1", "C1", "").open().gets(numbered(1))
			}
			fail(1)
			response, body := w.request(nil, "POST", "/", version, postBody("T1", "C1", "text"))
			if test.code == "" {
				if response.StatusCode != 200 {
					t.Errorf("a post gets %s", body)
				}
				return
			}
			wantCode(t, response, body, test.code)
			if got := w.slack.made("chat.postMessage"); len(got) != 0 {
				t.Errorf("Slack got %v", got)
			}
		})
	}
}

func TestNoticeMeetsFailures(t *testing.T) {
	t.Parallel()
	for name, failure := range map[string]slackAnswer{
		"limit":   {status: 429, retryAfter: "1"},
		"refusal": {body: `{"ok":false,"error":"is_archived"}`},
		"silence": {status: 500, body: "<html>"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := listening(t)
			stream := w.follow("T1", "C1", "").open()
			var once sync.Once
			var first, again time.Time
			w.slack.setAnswer(func(call slackCall) (answer slackAnswer) {
				if call.thread != "" {
					again = time.Now()
					once.Do(func() { first, answer = again, failure })
				}
				return answer
			})
			w.slack.become("C1", renamed)
			w.slack.say("T1", "C1", numbered(1))
			stream.pauses()
			if name == "limit" {
				w.notices(2)
				if waited := again.Sub(first); waited < time.Second {
					t.Errorf("the notice went out again after %s", waited)
				}
				return
			}
			eventually(t, "the failure is logged", func() bool { return strings.Contains(w.log(), "dropped the notice") })
			w.notices(1)
			if response, body := w.request(nil, "POST", "/", version, postBody("T1", "C9", "x")); response.StatusCode != 200 {
				t.Errorf("the hub answers %s", body)
			}
		})
	}
}

func TestNoticeAndTheHubsEnd(t *testing.T) {
	t.Parallel()
	limitOnce := func(w *world, retryAfter string) {
		var once sync.Once
		w.slack.setAnswer(func(call slackCall) (answer slackAnswer) {
			if call.thread != "" {
				once.Do(func() { answer = slackAnswer{status: 429, retryAfter: retryAfter} })
			}
			return answer
		})
	}
	t.Run("idle", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.routed("T1", goodPair("T1"), "0", "C1")
		w.startHub()
		stream := w.follow("T1", "C1", "").open()
		limitOnce(w, "1")
		w.slack.become("C1", renamed)
		w.slack.say("T1", "C1", numbered(1))
		stream.pauses()
		w.notices(2)
		eventually(t, "the hub exits", func() bool { return !w.hubRunning() })
	})
	t.Run("restart", func(t *testing.T) {
		t.Parallel()
		w := listening(t)
		stream := w.follow("T1", "C1", "").open()
		limitOnce(w, "3600")
		w.slack.become("C1", renamed)
		w.slack.say("T1", "C1", numbered(1))
		stream.pauses()
		w.notices(1)
		w.request(nil, "POST", "/", version, `{"op":"restart"}`)
		eventually(t, "the hub exits", func() bool { return !w.hubRunning() })
		w.notices(1)
	})
}

func TestNothingFromBeforeTheApproval(t *testing.T) {
	t.Parallel()
	w := listening(t)
	w.slack.say("T1", "C1", numbered(1)) // at 101
	w.slack.say("T1", "C1", numbered(3)) // at 103
	stream := w.followBody(subscribeAs(channelRecord{"C1", "private", "1970-01-01T00:01:42Z"}, "T1", "C1", root, "")).open()
	stream.gets(numbered(3))
	w.slack.deliver("T1", numbered(1))
	w.slack.deliver("T1", numbered(2)) // at 102, the approval's second
	stream.gets(numbered(2))
	stream.quiet()
}

func TestTestFailsOnAChange(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*world) *process{
		"before the post": func(w *world) *process {
			w.slack.become("C1", renamed)
			return w.start("test", "--repo=h/o/C1")
		},
		"before the subscribe": func(w *world) *process {
			w.slack.setAnswer(func(call slackCall) slackAnswer {
				if call.method == "chat.postMessage" {
					w.slack.become("C1", renamed)
				}
				return slackAnswer{}
			})
			return w.start("test", "--repo=h/o/C1")
		},
		"while it waits": func(w *world) *process {
			p, ts := w.testing()
			eventually(w.t, "the subscribe is checked", func() bool { return len(w.slack.made("conversations.info")) == 2 })
			w.slack.become("C1", renamed)
			w.slack.say("T1", "C1", reply("C1", ts, "901.000000", "hello"))
			return p
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.routed("T1", goodPair("T1"), "5m", "C1")
			status, stdout, stderr := change(w).ended(t)
			if status != 1 || stdout != "" || !strings.Contains(stderr, "rw-old") || !strings.Contains(stderr, "approval dialog") {
				t.Errorf("test exits %d, printing %q and %q", status, stdout, stderr)
			}
		})
	}
}

func TestUnapprovedRouteReachesNoHub(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.store("T1", goodPair("T1"))
	keys := []string{approvedIDKey, nameKey, visibilityKey, approvedAtKey}
	texts := []string{strings.Replace(approvedRoute("T1", "C1"), "channel: C1", "channel: C2", 1)}
	for _, key := range keys {
		texts = append(texts, strings.NewReplacer(key+": C1, ", "", key+": private, ", "", ", "+key+": 1970-01-01T00:00:00Z", "").Replace(approvedRoute("T1", "C1")))
	}
	for _, text := range texts {
		w.config("routes:\n  repo:h/o/r: " + text + "\n")
		for _, args := range [][]string{{"post", "--repo=h/o/r", "x"}, {"test", "--repo=h/o/r"}} {
			status, _, stderr := w.run(args...)
			if status != 1 || !strings.Contains(stderr, "`repo:h/o/r`") || !strings.Contains(stderr, "ask Claude to open the approval dialog") {
				t.Errorf("with %s %s exits %d with %q", text, args[0], status, stderr)
			}
		}
	}
	if w.hubsStarted() != 0 {
		t.Error("a hub was started")
	}
}

func TestVisibilityAndTimeOfTheChannelOperation(t *testing.T) {
	t.Parallel()
	w := listening(t)
	w.slack.change(func() { w.slack.date = time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC) })
	for want, is := range map[string]stubChannel{
		"private":                            {"n", true, false, false},
		"public":                             {"n", false, false, false},
		"private external-shared":            {"n", true, true, false},
		"public org-shared":                  {"n", false, false, true},
		"private external-shared org-shared": {"n", true, true, true},
	} {
		w.slack.become("C1", is)
		response, body := w.request(nil, "POST", "/", version, channelBody("T1", "C1"))
		if response.StatusCode != 200 || body != `{"name":"n","visibility":"`+want+`","at":"2020-02-03T04:05:06Z"}` {
			t.Errorf("the hub answers %d %s; want %s", response.StatusCode, body, want)
		}
	}
}
