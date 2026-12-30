package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const workDir = "/work/demo"

// conversing returns a world whose hub serves C1 and C2 of workspace T1, and
// whose config.yml has every turn posted. More settings are pairs of a
// variable's name and value.
func conversing(t *testing.T, settings ...string) *world {
	t.Helper()
	w := newWorld(t)
	for i := 0; i < len(settings); i += 2 {
		w.set(settings[i], settings[i+1])
	}
	w.routed("T1", goodPair("T1"), "5m", "C1", "C2")
	w.config("relay: turns\n" + w.readConfig())
	return w
}

// remote starts a session that is to run in Slack, in a checkout whose route is
// the channel's.
func (w *world) remote(channel string) *claude {
	w.t.Helper()
	w.set(enabledEnv, enabledValue)
	dir := w.checkout(channel, "git@h:o/"+channel+".git")
	return w.session(dir, dir)
}

// await returns the first message, passed over before or still to come, for which
// wanted returns true.
func (c *claude) await(wanted func(map[string]any) bool) map[string]any {
	c.t.Helper()
	if at := slices.IndexFunc(c.passed, wanted); at >= 0 {
		message := c.passed[at]
		c.passed = slices.Delete(c.passed, at, at+1)
		return message
	}
	for {
		message := c.next()
		if wanted(message) {
			return message
		}
		c.passed = append(c.passed, message)
	}
}

func isMethod(method string) func(map[string]any) bool {
	return func(message map[string]any) bool { return message["method"] == method }
}

// tool sends a tool call and returns the function that waits for its result.
func (c *claude) tool(name string, arguments any) (result func() (text string, failed bool)) {
	c.t.Helper()
	c.called++
	id := fmt.Sprintf("tool-%d", c.called)
	call, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments},
	})
	c.send(string(call))
	return func() (string, bool) {
		c.t.Helper()
		answer := c.await(func(message map[string]any) bool { return message["id"] == id })
		result, _ := answer["result"].(map[string]any)
		content, _ := result["content"].([]any)
		if len(content) != 1 || content[0].(map[string]any)["type"] != "text" {
			c.t.Fatalf("the tool %s answers %v", name, answer)
		}
		return content[0].(map[string]any)["text"].(string), result["isError"] == true
	}
}

// hook calls sync or post and returns what it has for the person.
func (c *claude) hook(name string, arguments map[string]string) string {
	c.t.Helper()
	text, failed := c.tool(name, arguments)()
	var output map[string]string
	if err := json.Unmarshal([]byte(text), &output); err != nil || failed || len(output) > 1 || len(output) == 1 && output["systemMessage"] == "" {
		c.t.Errorf("%s returns %q, failed %t", name, text, failed)
	}
	line := output["systemMessage"]
	for _, one := range strings.Split(line, "\n") {
		if line != "" && !strings.HasPrefix(one, "slack-remote-control: ") {
			c.t.Errorf("%s has the line %q", name, one)
		}
	}
	return line
}

func (c *claude) sync(id, title string) string {
	c.t.Helper()
	return c.hook(syncTool, map[string]string{"session_id": id, "cwd": workDir, "session_title": title})
}

// post ends a turn. tasks is what the hook gives as background_tasks.
func (c *claude) post(id, text, tasks string) string {
	c.t.Helper()
	return c.hook(postTool, map[string]string{"session_id": id, "cwd": workDir, "text": text, "background_tasks": tasks})
}

// silent checks that a hook's line is empty.
func silent(t *testing.T, line string) {
	t.Helper()
	if line != "" {
		t.Errorf("the person reads %q", line)
	}
}

// says checks that the hook's line holds each text.
func says(t *testing.T, line string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !strings.Contains(line, text) {
			t.Errorf("the person reads %q; want %q in it", line, text)
		}
	}
}

// input returns the content and the meta of the next message for the session.
func (c *claude) input() (content string, meta map[string]any) {
	c.t.Helper()
	params := c.await(isMethod(channelMethod))["params"].(map[string]any)
	return params["content"].(string), params["meta"].(map[string]any)
}

func (c *claude) gets(contents ...string) {
	c.t.Helper()
	for _, want := range contents {
		if got, _ := c.input(); got != want {
			c.t.Errorf("the session gets %q; want %q", got, want)
		}
	}
}

func (c *claude) verdict(id, behavior string) {
	c.t.Helper()
	params := c.await(isMethod(permissionMethod))["params"].(map[string]any)
	if len(params) != 2 || params["request_id"] != id || params["behavior"] != behavior {
		c.t.Errorf("the verdict is %v; want %s for %s", params, behavior, id)
	}
}

// none checks that no message of the methods waits to be read or comes soon.
func (c *claude) none(methods ...string) {
	c.t.Helper()
	time.Sleep(200 * time.Millisecond)
	c.called++
	id := fmt.Sprintf("ping-%d", c.called)
	c.send(`{"jsonrpc":"2.0","id":"` + id + `","method":"ping"}`)
	answer := c.await(func(message map[string]any) bool { return message["id"] == id })
	if answer["result"] == nil {
		c.t.Errorf("a ping gets %v", answer)
	}
	for _, method := range methods {
		if at := slices.IndexFunc(c.passed, isMethod(method)); at >= 0 {
			c.t.Errorf("the server sent %v", c.passed[at])
		}
	}
}

func (c *claude) requestPermission(id, tool, description, preview string) {
	c.t.Helper()
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": permissionRequestMethod, "params": map[string]string{
		"request_id": id, "tool_name": tool, "description": description, "input_preview": preview,
	}})
	c.send(string(line))
}

func (c *claude) signal(signal syscall.Signal) {
	c.t.Helper()
	if err := c.server.Signal(signal); err != nil {
		c.t.Fatal(err)
	}
}

// exits waits for the server's end and checks its status, which is -1 for one
// that was killed.
func (c *claude) exits(status int) {
	c.t.Helper()
	select {
	case err := <-c.ended:
		got := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			got = exit.ExitCode()
		}
		if got != status {
			c.t.Errorf("the server exits with status %d", got)
		}
	case <-time.After(patience):
		c.t.Fatal("the server does not exit")
	}
}

// roots returns the messages posted outside any thread, waiting until there are
// want.
func (w *world) roots(want int) []slackCall {
	w.t.Helper()
	var roots []slackCall
	eventually(w.t, fmt.Sprintf("%d root messages are posted", want), func() bool {
		roots = nil
		for _, call := range w.slack.made("chat.postMessage") {
			if call.thread == "" {
				roots = append(roots, call)
			}
		}
		return len(roots) >= want
	})
	if len(roots) != want {
		w.t.Errorf("Slack got the root messages %v; want %d", roots, want)
	}
	return roots
}

// inThread returns the posts in a thread.
func (w *world) inThread(thread string) []slackCall {
	var posts []slackCall
	for _, call := range w.slack.made("chat.postMessage") {
		if call.thread == thread {
			posts = append(posts, call)
		}
	}
	return posts
}

// holds waits until the thread holds the texts, and checks that it holds no
// other.
func (w *world) holds(thread string, texts ...string) {
	w.t.Helper()
	var got []string
	read := func() bool {
		got = nil
		for _, post := range w.inThread(thread) {
			got = append(got, post.text)
		}
		return slices.Equal(got, texts)
	}
	for end := time.Now().Add(patience); !read() && len(got) <= len(texts) && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if !read() {
		w.t.Errorf("the thread holds %q; want %q", got, texts)
	}
}

// followed waits until the hub has read threads that many times, and has checked
// channels as often beside a check for each message. It reads the thread and then
// checks the channel each time it starts to feed a stream over a connection.
func (w *world) followed(times int) {
	w.t.Helper()
	eventually(w.t, fmt.Sprintf("the hub opens %d streams", times), func() bool {
		messages := len(w.slack.made("chat.postMessage")) + len(w.slack.made("chat.update"))
		return len(w.slack.made("conversations.replies")) >= times && len(w.slack.made("conversations.info")) >= messages+times
	})
	time.Sleep(100 * time.Millisecond) // Slack's answer to the last check has still to reach the hub.
}

// answers makes a person's reply, newer than all that Slack was sent before.
func (w *world) answers(channel, thread, text string) (ts string) {
	w.slack.mu.Lock()
	ts = fmt.Sprintf("%d.%06d", len(w.slack.calls), 500000+w.slack.sent)
	w.slack.mu.Unlock()
	w.slack.say("T1", channel, reply(channel, thread, ts, text, `, "user": "U1"`))
	return ts
}

// clicks has the user click a button of a message.
func (w *world) clicks(user, channel, thread, action, id string) (envelopeID string) {
	return w.slack.interact("T1", `{"type":"block_actions", "user":{"id":"`+user+`"}, "channel":{"id":"`+channel+`"},
		"message":{"ts":"1.0","thread_ts":"`+thread+`"}, "actions":[{"action_id":"`+action+`","value":"`+id+`"}]}`)
}

// approvals makes Slack's clock agree with the times of the stub's messages, so
// that an approval from now on is newer than each message so far.
func (w *world) approvals() {
	w.slack.change(func() { w.slack.date = time.Unix(int64(len(w.slack.calls)+1), 0) })
}

func (w *world) stateOf(id string) string {
	data, _ := os.ReadFile(filepath.Join(w.state, sessionsDirName, id, sessionFileName))
	return string(data)
}

func (w *world) killHub() {
	w.t.Helper()
	if err := syscall.Kill(w.hubPID(), syscall.SIGKILL); err != nil {
		w.t.Fatal(err)
	}
	eventually(w.t, "the hub is gone", func() bool { return !w.hubRunning() })
}

func TestDormantSession(t *testing.T) {
	t.Parallel()
	for _, change := range []func(*world){
		func(w *world) { w.unset(enabledEnv) },
		func(w *world) { w.set(enabledEnv, "") },
		func(w *world) { w.set(enabledEnv, "0") },
		func(w *world) { w.set(enabledEnv, "true") },
	} {
		w := newWorld(t)
		w.config("[")
		dir := w.checkout("C1", "git@h:o/C1.git")
		change(w)
		c := w.session(dir, dir)
		c.requestPermission("abcde", "Bash", "", "")
		silent(t, c.sync("s1", "title"))
		silent(t, c.post("s1", "text", "[]"))
		if text, failed := c.tool(relayTool, map[string]string{"level": "what"})(); text != "slack-remote-control: not enabled for this session" || failed {
			t.Errorf("set_relay returns %q, failed %t", text, failed)
		}
		if entries, _ := os.ReadDir(w.state); len(entries) != 0 {
			t.Errorf("a dormant session left %v", entries)
		}
		w.routed("T1", goodPair("T1"), "5m", "C1")
		c.call(`{}`)
		c.succeeds("already approved")
		c.signal(syscall.SIGTERM)
		c.exits(0)
		if got := w.slack.made("chat.postMessage"); len(got) != 0 {
			t.Errorf("a dormant session posted %v", got)
		}
	}
}

func TestSetupFailures(t *testing.T) {
	t.Parallel()
	good := "routes:\n  repo:h/o/C1: " + approvedRoute("T1", "C1") + "\n"
	for name, test := range map[string]struct {
		dir    string // projectDirEnv; "C1" is the checkout
		config string
		says   string
	}{
		"no directory":   {"", good, projectDirEnv},
		"no origin":      {"plain", good, "checkout"},
		"no route":       {"C1", "routes:\n  repo:h/o/other: " + approvedRoute("T1", "C1") + "\n", "repo:h/o/C1"},
		"malformed":      {"C1", "idle-timeout: x\n" + good, "idle-timeout"},
		"relay":          {"C1", "relay: some\n" + good, "relay"},
		"other's relay":  {"C1", good + "  repo:h/o/other: {workspace: T1, channel: C2, relay: some}\n", "relay"},
		"pattern":        {"C1", "decision-patterns: ['(b']\n" + good, "(b"},
		"route's prefix": {"C1", good + "  repo:h/o/other: {workspace: T1, channel: C2, thread-prefix: x}\n", "thread-prefix"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.store("T1", goodPair("T1"))
			w.config(test.config)
			w.set(enabledEnv, enabledValue)
			dir := w.checkout("C1", "git@h:o/C1.git")
			if err := os.Mkdir(filepath.Join(w.root, "plain"), 0o700); err != nil {
				t.Fatal(err)
			}
			project := ""
			if test.dir != "" {
				project = filepath.Join(w.root, test.dir)
			}
			c := w.session(dir, project)
			line := c.sync("s1", "")
			says(t, line, test.says)
			if strings.Contains(line, "\n") {
				t.Errorf("the person reads %q", line)
			}
			silent(t, c.post("s1", "text", "[]"))
			silent(t, c.sync("s1", ""))
			if text, failed := c.tool(relayTool, map[string]string{"level": relayTurns})(); text != line || !failed {
				t.Errorf("set_relay returns %q, failed %t; want %q", text, failed, line)
			}
			if test.dir != "C1" {
				return
			}
			w.config(good)
			silent(t, c.sync("s1", ""))
			w.roots(1)
		})
	}
}

func TestSessionThread(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	w.config("thread-prefix: lap<top\n" + w.readConfig())
	c := w.remote("C1")
	silent(t, c.sync("s1", titlePlaceholder))
	host, _ := os.Hostname()
	thread := w.roots(1)[0]
	if want := "*lap&lt;top: demo*\ndemo · " + host; thread.text != want || thread.channel != "C1" {
		t.Errorf("the root message is %q in %s; want %q", thread.text, thread.channel, want)
	}
	silent(t, c.post("s1", "# Done\n**All** `**x**` & [here](https://x.y)\n- one", "[]"))
	silent(t, c.sync("s1", ""))
	silent(t, c.post("s1", "", "[]"))
	silent(t, c.sync("s1", ""))
	silent(t, c.post("s1", "Later.\n", `[{"id":"a"},{"id":"b"}]`))
	silent(t, c.sync("s1", ""))
	line := strings.Repeat("x", 3000)
	silent(t, c.post("s1", line+"\n"+line, "none"))
	w.holds(thread.posted, "*Done*\n*All* `**x**` &amp; <https://x.y|here>\n• one", "Later.\n_Still working: 2 in the background._", line, line)
	if got := w.slack.made("chat.update"); len(got) != 0 {
		t.Errorf("the root message was rewritten: %v", got)
	}

	silent(t, c.sync("s1", "new name"))
	silent(t, c.sync("s1", ""))
	silent(t, c.sync("s1", titlePlaceholder))
	silent(t, c.hook(postTool, map[string]string{"session_id": "s1", "cwd": "/other", "text": "", "background_tasks": ""}))
	if got := w.slack.made("chat.update"); len(got) != 1 || got[0].ts != thread.posted || got[0].channel != "C1" ||
		got[0].text != "*lap&lt;top: new name*\ndemo · "+host {
		t.Errorf("the updates are %v", got)
	}
	w.roots(1)
	want := "schema-version: 1\nworkspace: T1\nchannel: C1\nthread-ts: \"" + thread.posted + "\"\nname: 'lap<top: new name'\nlast-reply-ts: \"" + thread.posted + "\"\n"
	if got := w.stateOf("s1"); got != want {
		t.Errorf("session.yml is %s; want %s", got, want)
	}
	files, _ := os.ReadDir(filepath.Join(w.state, sessionsDirName, "s1"))
	if len(files) != 1 {
		t.Errorf("the session's directory holds %v", files)
	}
	for _, call := range w.slack.calls {
		if strings.Contains(call.token, "xapp") != (call.method == "apps.connections.open") {
			t.Errorf("Slack got %v", call)
		}
	}
}

func TestRelayLevels(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		top, route, session string
		all                 bool
	}{
		"default":            {"", "", "", false},
		"top":                {"relay: turns\n", "", "", true},
		"route":              {"", ", relay: turns", "", true},
		"route over top":     {"relay: turns\n", ", relay: decisions", "", false},
		"session":            {"", "", relayTurns, true},
		"session over route": {"relay: turns\n", ", relay: turns", relayDecisions, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := conversing(t)
			w.config(test.top + "decision-patterns: ['^Choose:']\nroutes:\n  repo:h/o/C1: " + strings.TrimSuffix(approvedRoute("T1", "C1"), "}") + test.route + "}\n")
			c := w.remote("C1")
			var want []string
			if test.session != "" {
				if text, failed := c.tool(relayTool, map[string]string{"level": test.session})(); failed {
					t.Errorf("set_relay returns %q", text)
				}
				want = append(want, "Relay: "+test.session+".")
			}
			silent(t, c.post("s1", "Why?\nBecause.", "[]"))
			silent(t, c.post("s1", "So:\n**Ship?**", "[]"))
			silent(t, c.post("s1", "Choose: a or b.\nI wait.", "[]"))
			if test.all {
				want = append(want, "Why?\nBecause.")
			}
			want = append(want, "So:\n*Ship?*", "Choose: a or b.\nI wait.")
			w.holds(w.roots(1)[0].posted, want...)
		})
	}
}

func TestAnswersAreRelayed(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	w.config("routes:\n  repo:h/o/C1: " + approvedRoute("T1", "C1") + "\n")
	c := w.remote("C1")
	silent(t, c.post("s1", "Chat 1.", "[]"))
	thread := w.roots(1)[0].posted

	// An answer that takes several turns.
	w.answers("C1", thread, "one")
	c.gets("one")
	silent(t, c.sync("s1", ""))
	silent(t, c.post("s1", "Looking.", `[{"id":"a"}]`))
	silent(t, c.post("s1", "Found it.", "[]"))
	silent(t, c.post("s1", "Chat 2.", "[]"))
	want := []string{"Looking.\n_Still working: 1 in the background._", "Found it."}
	w.holds(thread, want...)

	// The turn that holds the replies answers none of them.
	silent(t, c.sync("s1", ""))
	w.answers("C1", thread, "two")
	w.answers("C1", thread, "three")
	want = append(want, heldText, heldText)
	w.holds(thread, want...)
	silent(t, c.post("s1", "Chat 3.", "[]"))
	c.gets("two", "three")
	silent(t, c.sync("s1", ""))
	silent(t, c.post("s1", "Two.", "[]"))
	silent(t, c.post("s1", "Three.", "[]"))
	silent(t, c.post("s1", "Chat 4.", "[]"))
	want = append(want, "Two.", "Three.")
	w.holds(thread, want...)

	// A turn without a text pays too.
	w.answers("C1", thread, "four")
	c.gets("four")
	silent(t, c.sync("s1", ""))
	silent(t, c.post("s1", "", "[]"))
	silent(t, c.post("s1", "Chat 5.", "[]"))
	w.holds(thread, want...)

	w.answers("C1", thread, "five")
	c.gets("five")
	silent(t, c.sync("s1", ""))
	c.signal(syscall.SIGTERM)
	c.exits(0)
	silent(t, w.remote("C1").post("s1", "Chat 6.", "[]"))
	w.holds(thread, append(want, endedText, resumedText)...)
}

func TestSetRelay(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	one, two := w.remote("C1"), w.remote("C1")
	level := func(c *claude, level string) (string, bool) {
		return c.tool(relayTool, map[string]string{"level": level})()
	}
	silent(t, one.sync("s1", ""))
	first := w.roots(1)[0].posted
	silent(t, two.sync("s2", ""))
	second := w.roots(2)[1].posted
	if text, failed := level(one, "some"); !failed || !strings.Contains(text, "some") {
		t.Errorf("a wrong level gives %q, failed %t", text, failed)
	}
	if text, failed := one.tool(relayTool, map[string]int{"level": 57})(); !failed || !strings.Contains(text, "57") {
		t.Errorf("a level that is no string gives %q, failed %t", text, failed)
	}
	if text, failed := level(one, relayDecisions); failed || !strings.Contains(text, relayDecisions) {
		t.Errorf("set_relay returns %q, failed %t", text, failed)
	}
	silent(t, one.post("s1", "chat", "[]"))
	silent(t, two.post("s2", "chat", "[]"))
	one.requestPermission("abcde", "Bash", "", "")
	eventually(t, "the prompt is posted", func() bool { return len(w.inThread(first)) == 2 })
	one.signal(syscall.SIGINT)
	one.exits(0)

	again := w.remote("C1")
	silent(t, again.post("s1", "chat", "[]"))
	silent(t, again.post("s1", "Ship?", "[]"))
	w.holds(first, "Relay: decisions.", `Permission requested: Bash. Reply "yes abcde" or "no abcde".`, endedText, resumedText, "Ship?")
	w.holds(second, "chat")

	// Before a call has named the session there is no thread to tell.
	early := w.remote("C2")
	if text, failed := level(early, relayDecisions); failed {
		t.Errorf("an early set_relay returns %q", text)
	}
	silent(t, early.post("s3", "chat", "[]"))
	w.holds(w.roots(3)[2].posted, "Relay: decisions.")
	says(t, w.stateOf("s3"), "relay: decisions")
}

func TestSetRelayWithoutAThread(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]string{"before the first hook": relayTool, "after the first hook": syncTool} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := conversing(t)
			approved := w.readConfig()
			w.config("routes:\n  repo:h/o/C1: {workspace: T1, channel: C1}\n")
			c := w.remote("C1")
			if first == syncTool {
				silent(t, c.sync("s1", ""))
			}
			if text, failed := c.tool(relayTool, map[string]string{"level": relayDecisions})(); failed {
				t.Errorf("set_relay returns %q", text)
			}
			silent(t, c.sync("s1", ""))
			if got := w.stateOf("s1"); got != "schema-version: 1\nworkspace: T1\nchannel: C1\nrelay: decisions\n" {
				t.Errorf("session.yml is %s", got)
			}
			c.signal(syscall.SIGKILL)
			c.exits(-1)

			w.config(approved)
			again := w.remote("C1")
			silent(t, again.post("s1", "chat", "[]"))
			silent(t, again.post("s1", "Ship?", "[]"))
			w.holds(w.roots(1)[0].posted, "Relay: decisions.", "Ship?")
		})
	}
}

func TestReplyBecomesInput(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.post("s1", "Which?", "[]"))
	thread := w.roots(1)[0].posted
	ts := w.answers("C1", thread, "a &lt; b &amp;amp; c\\nd")
	content, meta := c.input()
	if content != "a < b &amp; c\nd" || len(meta) != 2 || meta["user"] != "U1" || meta["ts"] != ts {
		t.Errorf("the session gets %q with %v", content, meta)
	}
	silent(t, c.sync("s1", ""))
	w.answers("C1", thread, "one")
	w.holds(thread, "Which?", heldText)
	w.answers("C1", thread, "yes zzzzz")
	w.holds(thread, "Which?", heldText, heldText)
	c.none(channelMethod)
	silent(t, c.post("s1", "Done.", "[]"))
	c.gets("one", "yes zzzzz")
	posts := w.inThread(thread)
	if len(posts) != 4 || posts[3].text != "Done." {
		t.Errorf("before the held replies were delivered the thread held %v", posts)
	}
	c.none(channelMethod)
}

func TestDeliveryCheck(t *testing.T) {
	t.Parallel()
	w := conversing(t, deliveryWaitEnv, "500ms")
	c := w.remote("C1")
	silent(t, c.post("s1", "", "[]"))
	thread := w.roots(1)[0].posted
	w.answers("C1", thread, "one")
	c.gets("one")
	silent(t, c.sync("s1", ""))
	time.Sleep(700 * time.Millisecond)
	silent(t, c.post("s1", "", "[]"))
	w.holds(thread)
	w.answers("C1", thread, "two")
	w.answers("C1", thread, "three")
	c.gets("two", "three")
	w.holds(thread, undeliveredText, undeliveredText)
	if undeliveredText != "Reply not delivered: this session is not accepting Slack input. Launch it with "+
		"--dangerously-load-development-channels plugin:slack-remote-control@thevoskamps-remote-work, or use the cr wrapper from cc-tools "+
		"in TheVoskamps/claude-plugins-marketplace." {
		t.Errorf("the warning is %q", undeliveredText)
	}
}

func TestEachThreadHasItsSession(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	var sessions []*claude
	var threads []slackCall
	for n, channel := range []string{"C1", "C1", "C2"} {
		c := w.remote(channel)
		silent(t, c.post(fmt.Sprintf("s%d", n), "", "[]"))
		sessions, threads = append(sessions, c), w.roots(n+1)
		c.requestPermission("abcde", "Bash", "", "")
	}
	for n, c := range sessions {
		thread := threads[n]
		eventually(t, "the prompt is posted", func() bool { return len(w.inThread(thread.posted)) == 1 })
		w.answers(thread.channel, thread.posted, strconv.Itoa(n))
		c.gets(strconv.Itoa(n))
		w.clicks("U1", thread.channel, thread.posted, allowAction, "abcde")
		c.verdict("abcde", "allow")
	}
	lost := w.clicks("U1", "C1", "77.0", allowAction, "abcde")
	w.answers("C1", "77.0", "nobody")
	eventually(t, "the click is acknowledged", func() bool { return w.slack.acknowledged(lost) })
	for _, c := range sessions {
		c.none(channelMethod, permissionMethod)
	}
	if got := w.inThread("77.0"); len(got) != 0 || w.hubsStarted() != 1 {
		t.Errorf("a thread without a session holds %v; %d hubs", got, w.hubsStarted())
	}
}

func TestPermissionPrompts(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	c.requestPermission("abcde", "Bash", "List <files>", "ls `x` <!here>")
	c.none()
	silent(t, c.sync("s1", ""))
	thread := w.roots(1)[0].posted
	line := func(id string) string {
		return `Permission requested: Bash. Reply "yes ` + id + `" or "no ` + id + `".`
	}
	w.holds(thread, line("abcde"))
	prompt := w.inThread(thread)[0]
	var blocks, want any
	_ = json.Unmarshal([]byte(prompt.blocks), &blocks)
	_ = json.Unmarshal([]byte("[{\"type\":\"section\",\"text\":{\"type\":\"mrkdwn\",\"text\":\"*Permission requested: Bash*\\nList &lt;files&gt;\"}},"+
		"{\"type\":\"section\",\"text\":{\"type\":\"mrkdwn\",\"text\":\"```\\nls ˋxˋ ‹!here›\\n```\"}},"+
		`{"type":"section","text":{"type":"mrkdwn","text":"Reply \"yes abcde\" or \"no abcde\""}},`+
		`{"type":"actions","elements":[`+
		`{"type":"button","action_id":"allow","style":"primary","value":"abcde","text":{"type":"plain_text","text":"Allow"}},`+
		`{"type":"button","action_id":"deny","style":"danger","value":"abcde","text":{"type":"plain_text","text":"Deny"}}]}]`), &want)
	if got, wanted := plainJSON(blocks), plainJSON(want); want == nil || got != wanted {
		t.Errorf("the blocks are %s; want %s", got, wanted)
	}

	rewritten := func(count int, message, text string) {
		t.Helper()
		eventually(t, "the prompt is rewritten", func() bool { return len(w.slack.made("chat.update")) >= count })
		updates := w.slack.made("chat.update")
		last := updates[len(updates)-1]
		blocks := strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(last.blocks)
		if len(updates) != count || last.ts != message || last.text != text ||
			blocks != `[{"text":{"text":"`+text+`","type":"mrkdwn"},"type":"section"}]` {
			t.Errorf("the updates are %v; want %q for %s", updates, text, message)
		}
	}
	envelope := w.clicks("U7", "C1", thread, allowAction, "abcde")
	c.verdict("abcde", "allow")
	rewritten(1, prompt.posted, "Allowed by <@U7>: Bash")
	second := w.clicks("U8", "C1", thread, denyAction, "abcde")
	eventually(t, "the clicks are acknowledged", func() bool { return w.slack.acknowledged(envelope) && w.slack.acknowledged(second) })

	updates := 1
	for n, test := range []struct{ reply, behavior, says string }{
		{"yes fghij", "allow", "Allowed"}, {" Y FGHIJ ", "allow", "Allowed"}, {"no fghij", "deny", "Denied"}, {"\\nN fghij", "deny", "Denied"},
	} {
		c.requestPermission("fghij", "Bash", "", "")
		eventually(t, "the prompt is posted", func() bool { return len(w.inThread(thread)) == n+2 })
		message := w.inThread(thread)[n+1]
		w.answers("C1", thread, test.reply)
		c.verdict("fghij", test.behavior)
		updates++
		rewritten(updates, message.posted, test.says+" by <@U1>: Bash")
	}
	c.requestPermission("kmnop", "Write", "", "")
	eventually(t, "the prompt is posted", func() bool { return len(w.inThread(thread)) == 6 })
	message := w.inThread(thread)[5]
	w.clicks("U7", "C1", thread, denyAction, "kmnop")
	c.verdict("kmnop", "deny")
	updates++
	rewritten(updates, message.posted, "Denied by <@U7>: Write")

	// Answered at the terminal.
	c.requestPermission("qrstu", "Edit", "", "")
	eventually(t, "the prompt is posted", func() bool { return len(w.inThread(thread)) == 7 })
	message = w.inThread(thread)[6]
	silent(t, c.post("s1", "", `[{}]`))
	if got := len(w.slack.made("chat.update")); got != updates {
		t.Errorf("with work in the background the prompt was rewritten")
	}
	silent(t, c.post("s1", "", `[]`))
	updates++
	rewritten(updates, message.posted, "Answered at the terminal: Edit")
	w.clicks("U7", "C1", thread, allowAction, "qrstu")
	c.none(permissionMethod, channelMethod)
	w.answers("C1", thread, "yes qrstu")
	c.gets("yes qrstu")
	rewritten(updates, message.posted, "Answered at the terminal: Edit")
}

func TestUnreadableClickReachesThePerson(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	thread := w.roots(1)[0].posted
	c.requestPermission("abcde", "Bash", "", "")
	eventually(t, "the prompt is posted", func() bool { return len(w.inThread(thread)) == 1 })
	w.followed(1)
	w.slack.interact("T1", `{"type":"block_actions", "user":"U7", "channel":{"id":"C1"}, "message":{"ts":"1.0","thread_ts":"`+thread+`"}}`)
	var line string
	eventually(t, "the person is told", func() bool {
		line = c.sync("s1", "")
		return line != ""
	})
	says(t, line, "reading a click from Slack")
	w.clicks("U7", "C1", thread, allowAction, "abcde")
	c.verdict("abcde", "allow")
	silent(t, c.sync("s1", ""))
}

func TestSessionEnd(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		end    func(*claude)
		status int
		clean  bool
	}{
		"SIGINT":  {func(c *claude) { c.signal(syscall.SIGINT) }, 0, true},
		"SIGTERM": {func(c *claude) { c.signal(syscall.SIGTERM) }, 0, true},
		"signal and closed stdin": {func(c *claude) {
			c.signal(syscall.SIGTERM)
			c.stdin.Close()
		}, 0, true},
		"closed stdin": {func(c *claude) { c.stdin.Close() }, 0, false},
		"SIGKILL":      {func(c *claude) { c.signal(syscall.SIGKILL) }, -1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := conversing(t, finalWaitEnv, "1s")
			c := w.remote("C1")
			silent(t, c.sync("s1", "name"))
			thread := w.roots(1)[0].posted
			w.answers("C1", thread, "held")
			w.holds(thread, heldText)
			test.end(c)
			c.exits(test.status)
			last, greeting := contactLostText, contactBackText
			if test.clean {
				last, greeting = endedText, resumedText
			}
			if got := strings.Contains(w.stateOf("s1"), "ended: clean"); got != test.clean {
				t.Errorf("session.yml says that the session ended clean: %t", got)
			}
			w.holds(thread, heldText, last)
			time.Sleep(1200 * time.Millisecond)
			w.holds(thread, heldText, last)

			again := w.remote("C1")
			silent(t, again.sync("s1", "another"))
			w.holds(thread, heldText, last, greeting, heldText)
			if strings.Contains(w.stateOf("s1"), "ended") {
				t.Errorf("session.yml is %s", w.stateOf("s1"))
			}
			silent(t, again.post("s1", "Back.", "[]"))
			again.gets("held")
			w.holds(thread, heldText, last, greeting, heldText, "Back.")
			w.roots(1)
			if got := w.slack.made("chat.update"); len(got) != 1 || !strings.HasPrefix(got[0].text, "*another*\n") {
				t.Errorf("the updates are %v", got)
			}
		})
	}
}

func TestQuickResumeIsNoLoss(t *testing.T) {
	t.Parallel()
	w := conversing(t, finalWaitEnv, "2s")
	early := w.remote("C2")
	early.none()
	early.signal(syscall.SIGKILL)
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	thread := w.roots(1)[0].posted
	w.followed(1)
	c.signal(syscall.SIGKILL)
	c.exits(-1)
	silent(t, w.remote("C1").sync("s1", ""))
	w.followed(2)
	time.Sleep(2500 * time.Millisecond)
	w.holds(thread, contactBackText)
	w.roots(1)
}

func TestCleanExitBeforeTheResumeLine(t *testing.T) {
	t.Parallel()
	w := conversing(t, finalWaitEnv, "300ms")
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	thread := w.roots(1)[0].posted
	w.followed(1)
	c.signal(syscall.SIGKILL)
	c.exits(-1)
	w.holds(thread, contactLostText)

	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "chat.postMessage" {
			return slackAnswer{body: `{"ok":false,"error":"not_in_channel"}`}
		}
		return slackAnswer{}
	})
	c = w.remote("C1")
	says(t, c.sync("s1", ""), "not_in_channel")
	c.signal(syscall.SIGTERM)
	c.exits(0)
	says(t, w.stateOf("s1"), "ended: clean")

	w.slack.setAnswer(nil)
	silent(t, w.remote("C1").sync("s1", ""))
	w.holds(thread, contactLostText, contactBackText, resumedText)
}

func TestReplyHeldAfterANewerOne(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.post("s1", "", "[]"))
	thread := w.roots(1)[0].posted
	w.followed(1)
	w.slack.say("T1", "C1", reply("C1", thread, "900.000000", "newer"))
	c.gets("newer")
	silent(t, c.sync("s1", ""))
	says(t, w.stateOf("s1"), `last-reply-ts: "900.000000"`)
	w.slack.say("T1", "C1", reply("C1", thread, "800.000000", "older"))
	w.holds(thread, heldText)
	says(t, w.stateOf("s1"), `last-reply-ts: "799.999999"`)
	c.signal(syscall.SIGKILL)
	c.exits(-1)

	again := w.remote("C1")
	silent(t, again.post("s1", "", "[]"))
	again.gets("older", "newer")
	silent(t, again.sync("s1", ""))
	says(t, w.stateOf("s1"), `last-reply-ts: "900.000000"`)
}

func TestVerdictOlderThanAHeldReply(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	thread := w.roots(1)[0].posted
	c.requestPermission("abcde", "Bash", "", "")
	c.requestPermission("fghij", "Bash", "", "")
	eventually(t, "the prompts are posted", func() bool { return len(w.inThread(thread)) == 2 })
	w.followed(1)
	w.slack.say("T1", "C1", reply("C1", thread, "900.000000", "held"))
	eventually(t, "the reply is held", func() bool { return len(w.inThread(thread)) == 3 })
	w.slack.say("T1", "C1", reply("C1", thread, "950.000000", "yes abcde"))
	c.verdict("abcde", "allow")
	w.slack.say("T1", "C1", reply("C1", thread, "800.000000", "no fghij"))
	c.verdict("fghij", "deny")
	says(t, w.stateOf("s1"), `last-reply-ts: "899.999999"`)
	c.signal(syscall.SIGKILL)
	c.exits(-1)

	again := w.remote("C1")
	silent(t, again.post("s1", "", "[]"))
	again.gets("held", "yes abcde")
	again.none(channelMethod)
}

func TestSettleInEveryOrder(t *testing.T) {
	const start = "1.000000"
	// step tries all that can happen next: a reply arrives and is taken or held, or
	// the first held reply is taken.
	var step func(c conversation, coming, taken []string, order string)
	step = func(c conversation, coming, taken []string, order string) {
		last := c.state.LastReplyTS
		for _, held := range c.held {
			if compareTS(held.TS, last) <= 0 {
				t.Errorf("after%s the time %s leaves out the held %s", order, last, held.TS)
			}
		}
		for _, ts := range taken {
			if compareTS(ts, last) > 0 && !slices.ContainsFunc(c.held, func(held personReply) bool { return compareTS(held.TS, ts) < 0 }) {
				t.Errorf("after%s the time %s brings %s again", order, last, ts)
			}
		}
		for i, ts := range coming {
			rest := slices.Delete(slices.Clone(coming), i, i+1)
			took := c
			took.settle(ts)
			step(took, rest, append(slices.Clone(taken), ts), order+" taking "+ts)
			holds := c
			holds.held = append(slices.Clone(c.held), personReply{TS: ts})
			holds.settle(holds.settled)
			step(holds, rest, taken, order+" holding "+ts)
		}
		if len(c.held) > 0 {
			ts := c.held[0].TS
			c.held = c.held[1:]
			c.settle(ts)
			step(c, coming, append(slices.Clone(taken), ts), order+" delivering "+ts)
		}
	}
	// Without a session ID nothing is written.
	step(conversation{currentSession: currentSession{settled: start, state: sessionState{LastReplyTS: start}}},
		[]string{"800.000000", "900.000000", "950.000000", "970.000000"}, nil, "")
}

func TestAnotherSessionInOneServer(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	silent(t, c.sync("s2", ""))
	silent(t, c.post("s2", "Two.", "[]"))
	roots := w.roots(2)
	w.holds(roots[0].posted, endedText)
	w.holds(roots[1].posted, "Two.")
	says(t, w.stateOf("s1"), "ended: clean")
	w.answers("C1", roots[0].posted, "old")
	w.answers("C1", roots[1].posted, "new")
	c.gets("new")
	c.none(channelMethod)
}

func TestUnusableStateMakesANewThread(t *testing.T) {
	t.Parallel()
	for name, change := range map[string][2]string{
		"channel": {"channel: C1", "channel: C2"}, "workspace": {"workspace: T1", "workspace: T2"},
		"schema": {"schema-version: 1", "schema-version: 2"}, "fraction": {"schema-version: 1", "schema-version: 1.5"}, "malformed": {"channel: C1", "channel: ["},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := conversing(t)
			c := w.remote("C1")
			silent(t, c.sync("s1", ""))
			c.signal(syscall.SIGTERM)
			c.exits(0)
			path := filepath.Join(w.state, sessionsDirName, "s1", sessionFileName)
			if err := os.WriteFile(path, []byte(strings.Replace(w.stateOf("s1"), change[0], change[1], 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			silent(t, w.remote("C1").post("s1", "Anew.", "[]"))
			second := w.roots(2)[1]
			w.holds(second.posted, "Anew.")
			says(t, w.stateOf("s1"), "schema-version: 1", "workspace: T1", "channel: C1", `thread-ts: "`+second.posted+`"`)
		})
	}
}

func TestSlackFailuresReachThePerson(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	failing := func(method, reason string) {
		w.slack.setAnswer(func(call slackCall) slackAnswer {
			if call.method == method {
				return slackAnswer{body: `{"ok":false,"error":"` + reason + `"}`}
			}
			return slackAnswer{}
		})
	}
	failing("chat.postMessage", "not_in_channel")
	says(t, c.sync("s1", ""), "chat.postMessage", "not_in_channel")
	silent(t, c.sync("s1", ""))
	if got := len(w.slack.made("chat.postMessage")); got != 2 {
		t.Errorf("Slack got %d posts", got)
	}
	failing("chat.postMessage", "is_archived")
	says(t, c.sync("s1", ""), "is_archived")
	w.slack.setAnswer(nil)
	silent(t, c.sync("s1", ""))
	failing("chat.update", "cant_update_message")
	says(t, c.sync("s1", "x"), "chat.update", "cant_update_message")
	w.slack.setAnswer(nil)
	silent(t, c.sync("s1", "x"))
	if got := len(w.slack.made("chat.update")); got != 2 {
		t.Errorf("Slack got %d updates", got)
	}
}

func TestFailedStateWriteIsToldOnce(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	dir := filepath.Join(w.state, sessionsDirName, "s1")
	permit := func(mode os.FileMode) {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { permit(0o700) })
	const failure = "writing the session's state"

	// Each new name has the file written.
	permit(0o500)
	if line := c.sync("s1", "a"); !strings.Contains(line, failure) || strings.Contains(line, "\n") {
		t.Errorf("the person reads %q", line)
	}
	silent(t, c.sync("s1", "b"))
	silent(t, c.post("s1", "text", "[]"))
	if line := c.sync("", "c"); !strings.Contains(line, errNoSession.Error()) || strings.Contains(line, failure) {
		t.Errorf("the person reads %q", line)
	}
	silent(t, c.sync("", "d"))
	silent(t, c.sync("s1", "e"))

	permit(0o700)
	silent(t, c.sync("s1", "f"))
	says(t, w.stateOf("s1"), "name: f")
	permit(0o500)
	says(t, c.sync("s1", "g"), failure)

	// The end of the session writes the file too.
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "chat.postMessage" {
			return slackAnswer{body: `{"ok":false,"error":"not_in_channel"}`}
		}
		return slackAnswer{}
	})
	if line := c.sync("s2", ""); !strings.Contains(line, "not_in_channel") || strings.Contains(line, failure) {
		t.Errorf("the person reads %q", line)
	}
}

func TestFailedReplaceNamesNoTemporaryFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.MkdirAll(filepath.Join(path, "full"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{path, filepath.Join(path, "none", "file")} {
		first, second := replaceFile(target, nil, 0o600), replaceFile(target, nil, 0o600)
		if first == nil || second == nil || first.Error() != second.Error() || !strings.Contains(first.Error(), target+":") {
			t.Errorf("replacing %s fails with %v, then with %v", target, first, second)
		}
	}
}

func TestDropIsToldOnce(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.post("s1", "", "[]"))
	thread := w.roots(1)[0].posted
	w.followed(1)
	w.slack.sendAll("T1", `{"type":"disconnect","reason":"refresh_requested"}`)
	w.followed(2)
	w.slack.change(func() { w.slack.noHello = true })
	silent(t, c.post("s1", "", "[]"))
	w.slack.socketsOf("T1")[0].CloseNow()
	eventually(t, "the hub reconnects", func() bool { return len(w.slack.socketsOf("T1")) == 1 })
	c.none()
	if got := c.sync("s1", ""); got != "slack-remote-control: Contact with Slack lost." {
		t.Errorf("the person reads %q", got)
	}
	silent(t, c.post("s1", "", "[]"))
	w.slack.sendAll("T1", `{"type":"hello"}`)
	w.followed(3)
	c.none()
	if got := c.post("s1", "", "[]"); got != "slack-remote-control: Contact with Slack reestablished." {
		t.Errorf("the person reads %q", got)
	}
	silent(t, c.sync("s1", ""))
	w.holds(thread)
}

func TestHubCrash(t *testing.T) {
	t.Parallel()
	w := conversing(t, finalWaitEnv, "1s")
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	thread := w.roots(1)[0].posted
	c.requestPermission("abcde", "Bash", "", "")
	c.requestPermission("fghij", "Bash", "", "")
	eventually(t, "the prompts are posted", func() bool { return len(w.inThread(thread)) == 2 })
	w.answers("C1", thread, "held")
	eventually(t, "the reply is held", func() bool { return len(w.inThread(thread)) == 3 })
	silent(t, c.sync("s1", "")) // The hub has then answered the post before it.
	w.killHub()
	w.followed(2)
	w.clicks("U1", "C1", thread, allowAction, "abcde")
	c.verdict("abcde", "allow")
	w.answers("C1", thread, "no fghij")
	c.verdict("fghij", "deny")
	silent(t, c.post("s1", "Done.", "[]"))
	c.gets("held")
	if got := len(w.inThread(thread)); got != 4 {
		t.Errorf("the thread holds %d messages", got)
	}

	// The new hub got the text for a lost session too.
	c.signal(syscall.SIGKILL)
	eventually(t, "the loss is posted", func() bool {
		posts := w.inThread(thread)
		return posts[len(posts)-1].text == contactLostText
	})
}

// pausedSession returns a session that has a thread in C1 and got a change of the
// channel's name, and the function that answers its dialog.
func pausedSession(t *testing.T) (w *world, c *claude, thread string, answer func(string)) {
	t.Helper()
	w = conversing(t, finalWaitEnv, "300ms")
	c = w.remote("C1")
	silent(t, c.sync("s1", ""))
	thread = w.roots(1)[0].posted
	c.requestPermission("abcde", "Bash", "", "")
	eventually(t, "the prompt is posted", func() bool { return len(w.inThread(thread)) == 1 })
	w.answers("C1", thread, "held")
	eventually(t, "the reply is held", func() bool { return len(w.inThread(thread)) == 2 })
	w.followed(1)
	silent(t, c.sync("s1", "")) // The hub has then answered the post before it.
	w.slack.become("C1", renamed)
	envelope := w.clicks("U1", "C1", thread, allowAction, "abcde")
	question, answer := c.asked()
	if want := "`C1` is now `rw-old`, still private. Keep using it for repo:h/o/C1?"; question != want {
		t.Errorf("the question is %q; want %q", question, want)
	}
	eventually(t, "the click is acknowledged", func() bool { return w.slack.acknowledged(envelope) })
	return w, c, thread, answer
}

func (c *claude) asked() (question string, answer func(string)) {
	c.t.Helper()
	return c.dialog(c.await(isMethod("elicitation/create")))
}

// before returns the texts in the thread of a pausedSession, and more after them.
func before(more ...string) []string {
	return append([]string{`Permission requested: Bash. Reply "yes abcde" or "no abcde".`, heldText, renamedNotice}, more...)
}

func TestPauseUntilAYes(t *testing.T) {
	t.Parallel()
	w, c, thread, answer := pausedSession(t)
	silent(t, c.post("s1", "dropped", "[]"))
	w.answers("C1", thread, "dropped too")
	w.answers("C1", thread, "yes abcde")
	w.clicks("U1", "C1", thread, allowAction, "abcde")
	c.requestPermission("fghij", "Bash", "", "")
	silent(t, c.sync("s1", "new name"))
	c.none(permissionMethod, channelMethod, "elicitation/create")
	w.holds(thread, before()...)
	if got := w.slack.made("chat.update"); len(got) != 0 {
		t.Errorf("the pause rewrote %v", got)
	}

	follows := len(w.slack.made("conversations.replies"))
	w.approvals()
	answer(accept)
	w.holds(thread, before(approvedText)...)
	w.followed(follows + 1)
	c.none(permissionMethod, channelMethod)
	silent(t, c.post("s1", "After.", "[]"))
	w.answers("C1", thread, "hello")
	c.gets("hello")
	c.none(permissionMethod, channelMethod)
	w.holds(thread, before(approvedText, "After.")...)
	c.signal(syscall.SIGKILL)
	eventually(t, "the loss is posted", func() bool { return len(w.inThread(thread)) == len(before())+3 })
	again := w.remote("C1")
	silent(t, again.post("s1", "", "[]"))
	w.followed(follows + 2)
	again.none(permissionMethod, channelMethod)
}

func TestPauseAfterANo(t *testing.T) {
	t.Parallel()
	for _, no := range []string{decline, cancel} {
		w, c, thread, answer := pausedSession(t)
		answer(no)
		c.none("elicitation/create")
		if got := c.sync("s1", ""); got != "slack-remote-control: Slack stays stopped for this session. To change that, ask Claude to open the approval dialog." {
			t.Errorf("the person reads %q", got)
		}
		silent(t, c.post("s1", "dropped", "[]"))
		silent(t, c.sync("s1", ""))
		c.none("elicitation/create")
		w.holds(thread, before()...)
		w.approvals()
		approve := c.tool(approveTool, nil)
		_, answer = c.asked()
		answer(accept)
		if text, failed := approve(); failed || !strings.HasPrefix(text, "approved") {
			t.Errorf("approve_channel returns %q", text)
		}
		w.holds(thread, before(approvedText)...)
		silent(t, c.post("s1", "After.", "[]"))
		w.holds(thread, before(approvedText, "After.")...)
	}
}

func TestPauseWithoutADialog(t *testing.T) {
	t.Parallel()
	w, c, thread, answer := pausedSession(t)
	answer(`"error":{"code":-32602,"message":"no dialogs here"}`)
	c.none()
	says(t, c.sync("s1", ""), "C1", "rw-old", "stopped for this session", "ask Claude to open the approval dialog")
	silent(t, c.post("s1", "dropped", "[]"))

	// The channel becomes what it was.
	w.answers("C1", thread, "dropped too")
	w.slack.become("C1", stubChannel{name: "C1", isPrivate: true})
	if text, failed := c.tool(approveTool, nil)(); failed || !strings.HasPrefix(text, "already approved") {
		t.Errorf("approve_channel returns %q", text)
	}
	c.none("elicitation/create", channelMethod)
	w.holds(thread, before(approvedText)...)
	w.answers("C1", thread, "hello")
	c.gets("hello")
}

func TestChannelChangesAsThePauseEnds(t *testing.T) {
	t.Parallel()
	w, c, thread, answer := pausedSession(t)
	follows := len(w.slack.made("conversations.replies"))
	var changed atomic.Bool
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		// The first check after the approval is saved is the one for the post that tells of it.
		if call.method == "conversations.info" && strings.Contains(w.readConfig(), "rw-old") && changed.CompareAndSwap(false, true) {
			w.config(strings.ReplaceAll(w.readConfig(), "rw-old", "rw-new"))
			w.slack.become("C1", stubChannel{name: "rw-new", isPrivate: true})
		}
		return slackAnswer{}
	})
	answer(accept)
	w.holds(thread, before(approvedText)...)
	w.followed(follows + 1)
	w.clicks("U1", "C1", thread, allowAction, "abcde")
	c.verdict("abcde", "allow")
	eventually(t, "the prompt is rewritten", func() bool { return len(w.slack.made("chat.update")) == 1 })
	if got := w.stateOf("s1"); !changed.Load() || strings.Contains(got, "paused") {
		t.Errorf("the channel changed again: %t; session.yml is %s", changed.Load(), got)
	}
	silent(t, c.post("s1", "After.", "[]"))
	w.holds(thread, before(approvedText, "After.")...)
}

func TestPauseWithoutAStreamDropsClicks(t *testing.T) {
	t.Parallel()
	const unapproved = "routes:\n  repo:h/o/C1: {workspace: T1, channel: C1}\n"
	for name, test := range map[string]struct {
		stop func(*world)
		dies bool // the session is killed in the pause, and resumed once the route is approved
	}{
		"changed channel":    {stop: func(w *world) { w.slack.become("C1", renamed) }},
		"no approval":        {stop: func(w *world) { w.config(unapproved) }},
		"death in the pause": {stop: func(w *world) { w.config(unapproved) }, dies: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := conversing(t, finalWaitEnv, "1m")
			click := func(thread string) {
				t.Helper()
				envelope := w.clicks("U1", "C1", thread, allowAction, "abcde")
				eventually(t, "the click is acknowledged", func() bool { return w.slack.acknowledged(envelope) })
			}
			approved := w.readConfig()
			c := w.remote("C1")
			silent(t, c.sync("s1", ""))
			thread := w.roots(1)[0].posted
			w.followed(1)
			c.signal(syscall.SIGKILL)
			c.exits(-1)
			time.Sleep(200 * time.Millisecond) // The hub has still to notice that.
			click(thread)

			test.stop(w)
			again := w.remote("C1")
			silent(t, again.sync("s1", ""))
			_, answer := again.asked()
			click(thread)
			held, release := make(chan struct{}), make(chan struct{})
			var first atomic.Bool
			w.slack.setAnswer(func(call slackCall) slackAnswer {
				if call.method == "conversations.replies" && first.CompareAndSwap(false, true) {
					close(held)
					<-release
				}
				return slackAnswer{}
			})
			texts := []string{contactBackText, approvedText}
			if test.dies {
				says(t, w.stateOf("s1"), "paused: true")
				again.signal(syscall.SIGKILL)
				again.exits(-1)
				w.config(approved)
				again = w.remote("C1")
				silent(t, again.sync("s1", ""))
				texts = texts[:1]
			} else {
				w.approvals()
				answer(accept)
			}
			<-held
			// The stream starts once the request is there for a kept click to answer.
			again.requestPermission("abcde", "Bash", "", "")
			texts = append(texts, `Permission requested: Bash. Reply "yes abcde" or "no abcde".`)
			eventually(t, "the prompt is posted", func() bool { return len(w.inThread(thread)) == len(texts) })
			silent(t, again.sync("s1", "")) // The hub has then answered the post before it.
			close(release)
			w.followed(2)
			again.none(permissionMethod)
			w.holds(thread, texts...)
		})
	}
}

func TestPauseEndsOnceWithoutAStream(t *testing.T) {
	w := conversing(t)
	w.startHub()
	w.slack.become("C1", renamed)
	w.config(strings.Replace(w.readConfig(), "channel-name: C1", "channel-name: "+renamed.name, 1))
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		at := slices.IndexFunc(w.environ, func(setting string) bool { return strings.HasPrefix(setting, name+"="+w.root) })
		t.Setenv(name, strings.TrimPrefix(w.environ[at], name+"="))
	}
	t.Setenv("HOME", "")
	state := os.Getenv("XDG_STATE_HOME")
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.text == approvedText {
			// The server then finds no hub to subscribe at.
			_ = os.Setenv("XDG_STATE_HOME", "")
		}
		return slackAnswer{}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := newConversation(ctx, &sessionServer{out: io.Discard, jobs: newJobs(), waiting: map[string]chan rpcMessage{}})
	old := route{key: "repo:h/o/C1", workspace: "T1", channel: "C1", approvedID: "C1", record: recordOf("C1")}
	c.repo, c.route, c.pause = &repository{"h", "o", "C1"}, &old, &pause{of: old}
	c.id, c.recalled = "s1", true
	c.state = sessionState{Workspace: "T1", Channel: "C1", ThreadTS: root, Paused: true}
	c.endPause()
	if c.pause != nil || c.stream != nil || c.state.Paused {
		t.Errorf("the pause is %v and the stream %v", c.pause, c.stream)
	}
	if err := os.Setenv("XDG_STATE_HOME", state); err != nil {
		t.Fatal(err)
	}
	if err := c.prepare(); err != nil || c.stream == nil {
		t.Errorf("the next call gives %v, and the stream %v", err, c.stream)
	}
	w.holds(root, approvedText)
}

func TestClickAfterALaterPauseIsDropped(t *testing.T) {
	first, second, third := &threadStream{}, &threadStream{}, &threadStream{}
	first.next = second
	if !first.leadsTo(first) || !first.leadsTo(second) || first.leadsTo(third) || first.leadsTo(nil) {
		t.Error("a stream leads to another one than those that listen put in its place")
	}
}

func TestExitDuringAPause(t *testing.T) {
	t.Parallel()
	w, c, thread, _ := pausedSession(t)
	c.signal(syscall.SIGTERM)
	c.exits(0)
	time.Sleep(500 * time.Millisecond)
	w.holds(thread, before()...)
}

func TestResumeAfterAPause(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		signal   syscall.Signal
		status   int
		greeting string
	}{
		"clean exit": {syscall.SIGTERM, 0, resumedText},
		"kill":       {syscall.SIGKILL, -1, contactBackText},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, c, thread, _ := pausedSession(t)
			w.answers("C1", thread, "dropped")
			says(t, w.stateOf("s1"), "paused: true")
			w.slack.become("C1", stubChannel{name: "C1", isPrivate: true})
			c.signal(test.signal)
			c.exits(test.status)

			follows := len(w.slack.made("conversations.replies"))
			again := w.remote("C1")
			silent(t, again.post("s1", "", "[]"))
			w.followed(follows + 1)
			again.none(channelMethod, "elicitation/create")
			w.holds(thread, before(test.greeting)...)
			if got := w.stateOf("s1"); strings.Contains(got, "paused") {
				t.Errorf("session.yml is %s", got)
			}
			w.answers("C1", thread, "hello")
			again.gets("hello")
		})
	}
}

func TestNewerHubRefusesAPausedSession(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	w.config("routes:\n  repo:h/o/C1: {workspace: T1, channel: C1}\n")
	w.set(versionEnv, "1.2.0")
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	c.asked()
	w.killHub()
	w.set(versionEnv, "1.5.0")
	w.startHub()
	const refusal = "This session runs slack-remote-control 1.2.0, and the hub runs 1.5.0."
	if text, failed := c.tool(approveTool, nil)(); !failed || !strings.Contains(text, refusal) {
		t.Errorf("approve_channel returns %q, failed %t", text, failed)
	}
	says(t, c.sync("s1", ""), "slack-remote-control: "+refusal)
	silent(t, c.post("s1", "x", "[]"))
	w.roots(0)
}

func TestRefusalIsToldOnceInAPause(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	w.config("routes:\n  repo:h/o/C1: {workspace: T1, channel: C1}\n")
	w.set(versionEnv, "1.5.0")
	w.startHub()
	w.set(versionEnv, "1.2.0")
	c := w.remote("C1")
	var lines string
	eventually(t, "the person is told of the pause", func() bool {
		lines += c.sync("s1", "")
		return strings.Contains(lines, stoppedEnding)
	})
	lines += c.sync("s1", "")
	says(t, lines, "is not approved; "+stoppedEnding)
	if got := strings.Count(lines, "This session runs slack-remote-control 1.2.0, and the hub runs 1.5.0."); got != 1 {
		t.Errorf("the person reads the refusal %d times in %q", got, lines)
	}
	silent(t, c.sync("s1", ""))
}

func TestRefusalIsToldWhateverElseFails(t *testing.T) {
	t.Parallel()
	const refusal = "This session runs slack-remote-control 1.2.0, and the hub runs 1.5.0."
	for name, test := range map[string]struct{ config, id, says string }{
		"config":     {"[", "s1", configFileName},
		"no route":   {"routes:\n", "s1", "repo:h/o/C1"},
		"no session": {"", "", errNoSession.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := conversing(t)
			w.set(versionEnv, "1.5.0")
			w.startHub()
			w.set(versionEnv, "1.2.0")
			c := w.remote("C1")
			if text, failed := c.tool(approveTool, nil)(); !failed || !strings.Contains(text, refusal) {
				t.Errorf("approve_channel returns %q, failed %t", text, failed)
			}
			if test.config != "" {
				w.config(test.config)
			}
			says(t, c.post(test.id, "", "[]"), "slack-remote-control: "+refusal, test.says)
			silent(t, c.sync(test.id, ""))
			w.roots(0)
		})
	}
}

func TestVerdictIsSettledBeforeTheRewrite(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	thread := w.roots(1)[0].posted
	c.requestPermission("abcde", "Bash", "", "")
	eventually(t, "the prompt is posted", func() bool { return len(w.inThread(thread)) == 1 })
	w.followed(1)
	rewriting, release := make(chan struct{}), make(chan struct{})
	w.slack.setAnswer(func(call slackCall) slackAnswer {
		if call.method == "chat.update" {
			close(rewriting)
			<-release
		}
		return slackAnswer{}
	})
	ts := w.answers("C1", thread, "yes abcde")
	c.verdict("abcde", "allow")
	<-rewriting
	says(t, w.stateOf("s1"), `last-reply-ts: "`+ts+`"`)
	c.signal(syscall.SIGKILL)
	c.exits(-1)
	close(release)
	w.slack.setAnswer(nil)
	again := w.remote("C1")
	silent(t, again.post("s1", "", "[]"))
	w.followed(2)
	again.none(channelMethod)
}

func TestClickOutlivesANewSubscribe(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	thread := w.roots(1)[0].posted
	c.requestPermission("abcde", "Bash", "", "")
	eventually(t, "the prompt is posted", func() bool { return len(w.inThread(thread)) == 1 })
	w.followed(1)
	held, release := w.holdCheck()
	defer close(release)
	w.clicks("U1", "C1", thread, allowAction, "abcde")
	<-held
	// Another approval of the same channel makes the session subscribe again.
	w.config(strings.ReplaceAll(w.readConfig(), recordOf("C1").At, "1970-01-01T00:00:01Z"))
	silent(t, c.sync("s1", ""))
	c.verdict("abcde", "allow")
}

func TestUnapprovedRoute(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	w.config("relay: turns\nroutes:\n  repo:h/o/C1: {workspace: T1, channel: C1}\n")
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	_, answer := c.asked()
	silent(t, c.post("s1", "dropped", "[]"))
	w.approvals()
	answer(accept)
	eventually(t, "the approval is saved", func() bool { return strings.Contains(w.readConfig(), "channel-approved-id") })
	c.none("elicitation/create")
	w.roots(0)
	silent(t, c.post("s1", "First.", "[]"))
	w.holds(w.roots(1)[0].posted, "First.")
}

func TestApprovalInAnotherSession(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	one, two := w.remote("C1"), w.remote("C1")
	silent(t, one.post("s1", "", "[]"))
	silent(t, two.post("s2", "", "[]"))
	roots := w.roots(2)
	w.followed(2)
	w.slack.become("C1", renamed)
	w.answers("C1", roots[0].posted, "x")
	_, answer := one.asked()
	_, other := two.asked()
	w.approvals()
	answer(accept)
	w.holds(roots[0].posted, renamedNotice, approvedText)
	w.holds(roots[1].posted, renamedNotice)
	silent(t, two.post("s2", "Two.", "[]"))
	w.holds(roots[1].posted, renamedNotice, approvedText, "Two.")
	other(decline)
	two.none()
	silent(t, two.sync("s2", ""))
}

func TestApprovalBeforeTheHubNotices(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	one, two, three := w.remote("C1"), w.remote("C1"), w.remote("C1")
	for n, c := range []*claude{one, two, three} {
		silent(t, c.post(fmt.Sprintf("s%d", n), "", "[]"))
	}
	roots := w.roots(3)
	w.followed(3)
	w.slack.become("C1", renamed)
	w.approvals()
	approve := one.tool(approveTool, nil)
	_, answer := one.asked()
	answer(accept)
	if text, failed := approve(); failed {
		t.Errorf("approve_channel returns %q", text)
	}
	silent(t, two.post("s1", "", "[]"))
	w.followed(5)
	w.answers("C1", roots[0].posted, "one")
	w.answers("C1", roots[1].posted, "two")
	one.gets("one")
	two.gets("two")
	w.holds(roots[0].posted)
	w.holds(roots[1].posted)

	// The third session learned of the change from the hub, reads config.yml
	// before it asks, and finds the approval.
	w.answers("C1", roots[2].posted, "three")
	w.holds(roots[2].posted, renamedNotice, approvedText)
	three.none("elicitation/create", channelMethod)
}

func TestMovedRouteKeepsTheThread(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	c := w.remote("C1")
	silent(t, c.sync("s1", ""))
	w.config("relay: turns\nroutes:\n  repo:h/o/C1: " + approvedRoute("T1", "C2") + "\n")
	silent(t, c.post("s1", "Here.", "[]"))
	root := w.roots(1)[0]
	w.holds(root.posted, "Here.")
	if got := w.inThread(root.posted)[0].channel; got != "C1" {
		t.Errorf("the turn went to %s", got)
	}
}

func TestNewerHubSilencesASession(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	w.set(versionEnv, "1.5.0")
	w.startHub()
	w.set(versionEnv, "1.2.0")
	c := w.remote("C1")
	line := c.sync("s1", "")
	says(t, line, "slack-remote-control: This session runs slack-remote-control 1.2.0, and the hub runs 1.5.0.", "until it runs slack-remote-control 1.3.0 or later.")
	silent(t, c.post("s1", "x", "[]"))
	connections := w.slack.made("chat.postMessage")
	if len(connections) != 0 || w.hubsStarted() != 1 {
		t.Errorf("Slack got %v; %d hubs", connections, w.hubsStarted())
	}
}

func TestNewerSessionReplacesTheHub(t *testing.T) {
	t.Parallel()
	w := conversing(t)
	w.set(versionEnv, "1.2.0")
	old := w.remote("C1")
	silent(t, old.post("s1", "", "[]"))
	w.followed(1)
	w.set(versionEnv, "1.4.0")
	silent(t, w.remote("C1").post("s2", "Two.", "[]"))
	roots := w.roots(2)
	w.followed(3)
	w.answers("C1", roots[0].posted, "still here")
	old.gets("still here")
	silent(t, old.sync("s1", ""))
	w.holds(roots[0].posted)
	w.holds(roots[1].posted, "Two.")
	if data, _ := os.ReadFile(filepath.Join(w.state, minHubVersionFileName)); strings.TrimSpace(string(data)) != "1.4.0" {
		t.Errorf("%s holds %q", minHubVersionFileName, data)
	}
	if !strings.Contains(w.log(), "hub 1.4.0 started") || strings.Count(w.log(), "hub exited") != 1 {
		t.Errorf("the log is %s", w.log())
	}
}

func TestShippedManifestTurnsInteractivityOn(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "slack-app-manifest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Settings struct {
			Interactivity struct {
				Enabled bool `yaml:"is_enabled"`
			}
		}
	}
	if err := yaml.Unmarshal(data, &manifest); err != nil || !manifest.Settings.Interactivity.Enabled {
		t.Errorf("the manifest leaves interactivity off, %v", err)
	}
}

func TestShippedHooks(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	type hook struct {
		Type, Server, Tool string
		Input              map[string]string
	}
	var declared struct {
		Hooks map[string][]struct{ Hooks []hook }
	}
	if err := json.Unmarshal(data, &declared); err != nil {
		t.Fatal(err)
	}
	want := map[string]hook{
		"UserPromptSubmit": {"mcp_tool", channelSource, syncTool, map[string]string{
			"session_id": "${session_id}", "cwd": "${cwd}", "session_title": titlePlaceholder,
		}},
		"Stop": {"mcp_tool", channelSource, postTool, map[string]string{
			"session_id": "${session_id}", "cwd": "${cwd}", "text": "${last_assistant_message}", "background_tasks": "${background_tasks}",
		}},
	}
	for event, wanted := range want {
		if got := declared.Hooks[event]; len(got) != 1 || len(got[0].Hooks) != 1 || plainJSON(got[0].Hooks[0]) != plainJSON(wanted) {
			t.Errorf("%s has the hooks %v; want %v", event, got, wanted)
		}
	}
	if len(declared.Hooks) != len(want) {
		t.Errorf("hooks.json declares %v", declared.Hooks)
	}
}
