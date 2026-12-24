package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// claude is a Claude Code session as its session server sees it.
type claude struct {
	t      *testing.T
	server *os.Process
	stdin  io.WriteCloser
	lines  chan string
	ended  chan error
	called int
	passed []map[string]any // the messages that await has passed over
}

// session starts a session server in dir, with projectDir as the value of
// projectDirEnv, even when it is empty.
func (w *world) session(dir, projectDir string) *claude {
	w.t.Helper()
	command := exec.Command(os.Args[0], sessionSubcommand)
	command.Dir, command.Stderr = dir, os.Stderr
	command.Env = append(command.Env, w.environ...)
	command.Env = append(command.Env, projectDirEnv+"="+projectDir)
	c := &claude{t: w.t, lines: make(chan string, 100), ended: make(chan error, 1)}
	var err error
	if c.stdin, err = command.StdinPipe(); err != nil {
		w.t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		w.t.Fatal(err)
	}
	c.server = command.Process
	go func() {
		output := bufio.NewReader(stdout)
		for {
			line, err := output.ReadString('\n')
			if err != nil {
				break
			}
			c.lines <- line
		}
		close(c.lines)
		c.ended <- command.Wait()
	}()
	w.t.Cleanup(func() { _ = command.Process.Kill() })
	return c
}

func (c *claude) send(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.stdin, line+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

// next returns the server's next message.
func (c *claude) next() map[string]any {
	c.t.Helper()
	select {
	case line, open := <-c.lines:
		var message map[string]any
		if !open || json.Unmarshal([]byte(line), &message) != nil || message["jsonrpc"] != "2.0" {
			c.t.Fatalf("the server writes %q", line)
		}
		return message
	case <-time.After(patience):
		c.t.Fatal("the server writes nothing")
	}
	return nil
}

// call calls approve_channel with the arguments, which are JSON.
func (c *claude) call(arguments string) {
	c.t.Helper()
	c.called++
	c.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":"call-%d","method":"tools/call","params":{"name":"approve_channel","arguments":%s}}`, c.called, arguments))
}

// question returns the question of the next message, which must be a dialog's,
// and the function that answers it with a JSON-RPC result or error.
func (c *claude) question() (question string, answer func(string)) {
	c.t.Helper()
	return c.dialog(c.next())
}

func (c *claude) dialog(message map[string]any) (question string, answer func(string)) {
	c.t.Helper()
	params, _ := message["params"].(map[string]any)
	if schema, _ := json.Marshal(params["requestedSchema"]); message["method"] != "elicitation/create" || params["mode"] != "form" ||
		string(schema) != `{"properties":{},"type":"object"}` || len(params) != 3 {
		c.t.Fatalf("the server sends %v", message)
	}
	id, _ := json.Marshal(message["id"])
	return params["message"].(string), func(outcome string) {
		c.t.Helper()
		c.send(`{"jsonrpc":"2.0","id":` + string(id) + `,` + outcome + `}`)
	}
}

const (
	accept  = `"result":{"action":"accept","content":{}}`
	decline = `"result":{"action":"decline"}`
	cancel  = `"result":{"action":"cancel"}`
)

// result returns the text of the next message, which must be a tool's result.
func (c *claude) result() (text string, failed bool) {
	c.t.Helper()
	message := c.next()
	var result struct {
		Content []struct{ Type, Text string }
		IsError bool
	}
	data, _ := json.Marshal(message["result"])
	if err := json.Unmarshal(data, &result); err != nil || len(result.Content) != 1 || result.Content[0].Type != "text" {
		c.t.Fatalf("the server answers %v", message)
	}
	text = result.Content[0].Text
	if result.IsError != strings.HasPrefix(text, "slack-remote-control: ") {
		c.t.Errorf("isError is %t with the text %q", result.IsError, text)
	}
	return text, result.IsError
}

func (c *claude) succeeds(says string) {
	c.t.Helper()
	if text, failed := c.result(); failed || !strings.HasPrefix(text, says) {
		c.t.Errorf("the tool returns %q, failed %t; want %q", text, failed, says)
	}
}

func (c *claude) fails(says ...string) {
	c.t.Helper()
	text, failed := c.result()
	for _, want := range says {
		if !failed || !strings.Contains(text, want) {
			c.t.Errorf("the tool returns %q, failed %t; want it to fail and say %q", text, failed, want)
		}
	}
}

func TestSessionProtocol(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	c := w.session(w.root, "")
	for _, test := range []struct{ line, want string }{
		{`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"elicitation":{}}}}`,
			`{"id":0,"jsonrpc":"2.0","result":{"capabilities":{"experimental":{"claude/channel":{},"claude/channel/permission":{}},"tools":{}},"instructions":"Messages from Slack arrive as \u003cchannel source=\"plugin:slack-remote-control:slack\" ...\u003e. `},
		{`{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
			`"protocolVersion":"2025-11-25","serverInfo":{"name":"slack-remote-control","version":"0.0.0-dev"}}}`},
		{`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + `{"jsonrpc":"2.0","method":"notifications/what","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","id":"p","method":"ping"}`, `{"id":"p","jsonrpc":"2.0","result":{}}`},
		{`{"jsonrpc":"2.0","id":3,"method":"resources/list"}`, `{"error":{"code":-32601,"message":"method not found"},"id":3,"jsonrpc":"2.0"}`},
		{`{"jsonrpc":`, `-32700`},
		{``, `-32700`},
		{`[]`, `-32600`},
		{`null`, `-32600`},
		{`{"jsonrpc":"2.0"}`, `-32600`},
		{`{"id":4,"method":"ping"}`, `-32600`},
		{`{"jsonrpc":"2.0","id":4,"method":5}`, `"id":4`},
		{`{"jsonrpc":"2.0","id":null,"method":"ping"}`, `-32600`},
		{`{"jsonrpc":"2.0","id":{},"method":"ping"}`, `"id":null`},
		{`{"jsonrpc":"2.0","id":"question-9","result":{}}` + "\n" + `{"jsonrpc":"2.0","id":null,"error":{"code":1,"message":""}}` + "\n" +
			`{"jsonrpc":"2.0","id":5,"method":"ping"}`, `"id":5`},
		{`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"dance"}}`, `dance`},
	} {
		c.send(test.line)
		if got, _ := json.Marshal(c.next()); !strings.Contains(string(got), test.want) {
			t.Errorf("%s gets %s; want %s", test.line, got, test.want)
		}
	}
	c.send(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`)
	var names []string
	for _, tool := range c.next()["result"].(map[string]any)["tools"].([]any) {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"approve_channel", "post", "set_relay", "sync"}) {
		t.Errorf("the tools are %v", names)
	}
	c.stdin.Close()
	select {
	case err := <-c.ended:
		if err != nil {
			t.Errorf("the server ends with %v", err)
		}
	case <-time.After(patience):
		t.Error("the server outlives its stdin")
	}
	if entries, _ := os.ReadDir(w.state); len(entries) != 0 || len(w.slack.calls) != 0 {
		t.Errorf("without a tool call the server left %v and called Slack %v", entries, w.slack.calls)
	}
}

func TestSignalAfterStdinFails(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// On a slow machine the signal can miss signalGrace, or overtake the failure.
	eventually(t, "a server ends well and reports its stdin", func() bool {
		ours, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer ours.Close()
		accepted, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := accepted.(*net.TCPConn).File()
		accepted.Close()
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		command := exec.Command(os.Args[0], sessionSubcommand)
		command.Env, command.Dir = w.environ, w.root
		command.Stdin, command.Stdout, command.Stderr = theirs, theirs, &stderr
		err = command.Start()
		theirs.Close()
		if err != nil {
			t.Fatal(err)
		}
		// An answer shows that the server handles signals.
		if _, err := io.WriteString(ours, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"); err != nil {
			t.Error(err)
		}
		if _, err := bufio.NewReader(ours).ReadString('\n'); err != nil {
			t.Error(err)
		}
		// Without a linger, Close resets the connection, which fails the server's read.
		if err := ours.(*net.TCPConn).SetLinger(0); err != nil {
			t.Error(err)
		}
		ours.Close()
		time.Sleep(signalGrace / 5)
		_ = command.Process.Signal(syscall.SIGTERM)
		return command.Wait() == nil && strings.HasPrefix(stderr.String(), "slack-remote-control: reading stdin: ")
	})
}

func TestShippedServerDeclaration(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", ".mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var declared struct {
		Servers map[string]struct {
			Type, Command string
			Args          []string
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &declared); err != nil {
		t.Fatal(err)
	}
	slack := declared.Servers["slack"]
	if len(declared.Servers) != 1 || slack.Type != "stdio" || slack.Command != "${CLAUDE_PLUGIN_ROOT}/bin/slack-remote-control" ||
		len(slack.Args) != 1 || slack.Args[0] != sessionSubcommand {
		t.Errorf(".mcp.json declares %v", declared.Servers)
	}
}

func TestApproveAChannel(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.config("# mine\nroutes:\n  repo:h/o/r:  # the repo\n    workspace: T1  # my team\n    channel: C1  # was a name\n\n  org:h/o: {workspace: T1, channel: C2}\n")
	w.store("T1", goodPair("T1"))
	at := time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC)
	w.slack.change(func() { w.slack.date = at })
	w.slack.become("C1", stubChannel{name: "remote-work", isPrivate: true})
	c := w.session(w.root, "")

	c.call(`{"repo":"h/o/r"}`)
	question, answer := c.question()
	if question != "Use the Slack channel `remote-work`, which is private, for repo:h/o/r?" {
		t.Errorf("the question is %q", question)
	}
	c.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if got := c.next(); got["id"] != 1.0 || got["result"] == nil {
		t.Errorf("during a dialog a ping gets %v", got)
	}
	// An edit made while the dialog is open.
	w.config("# mine\nidle-timeout: 7m # new\n" + strings.TrimPrefix(w.readConfig(), "# mine\n"))
	w.slack.change(func() { w.slack.date = at.Add(time.Minute) })
	answer(accept)
	c.succeeds("approved")
	want := "# mine\nidle-timeout: 7m # new\nroutes:\n  repo:h/o/r:  # the repo\n    workspace: T1  # my team\n    channel: C1  # was a name\n" +
		"    channel-approved-id: C1\n    channel-name: remote-work\n    channel-visibility: private\n    channel-approved: 2020-02-03T04:06:06Z\n" +
		"\n  org:h/o: {workspace: T1, channel: C2}\n"
	if got := w.readConfig(); got != want {
		t.Errorf("config.yml is %s; want %s", got, want)
	}
	if status, _, stderr := w.run("post", "--repo=h/o/r", "x"); status != 0 {
		t.Errorf("after the approval post fails: %s", stderr)
	}
	c.call(`{"repo":"h/o/r"}`)
	c.succeeds("already approved: `remote-work`, private")

	// The hub stops the channel, and a new approval starts it again.
	stream := w.followBody(subscribeAs(channelRecord{"remote-work", "private", "1970-01-01T00:00:00Z"}, "T1", "C1", root, "")).open()
	w.slack.become("C1", stubChannel{name: "rw-old", isExtShared: true})
	if status, _, stderr := w.run("post", "--repo=h/o/r", "x"); status != 1 || !strings.Contains(stderr, "rw-old") {
		t.Errorf("on a changed channel post exits %d with %q", status, stderr)
	}
	stream.pauses()
	c.call(`{"repo":"h/o/r"}`)
	question, answer = c.question()
	if question != "`remote-work` is now `rw-old`. It was private and is now public, shared with another organization. Keep using it for repo:h/o/r?" {
		t.Errorf("the question is %q", question)
	}
	answer(accept)
	c.succeeds("approved")
	if status, _, stderr := w.run("post", "--repo=h/o/r", "x"); status != 0 || w.hubsStarted() != 1 {
		t.Errorf("after the new approval post exits %d with %q; %d hubs", status, stderr, w.hubsStarted())
	}
}

func TestQuestions(t *testing.T) {
	approved := route{key: "org:h/o", channel: "C1", approvedID: "C1", record: channelRecord{"remote-work", "private", "2026-12-18T09:30:00Z"}}
	moved := approved
	moved.channel = "C2"
	for want, test := range map[string]struct {
		of route
		is channelRecord
	}{
		"Use the Slack channel `remote-work`, which is private, for org:h/o?":                         {moved, approved.record},
		"`remote-work` is now `rw-old`, still private. Keep using it for org:h/o?":                    {approved, channelRecord{Name: "rw-old", Visibility: "private"}},
		"`remote-work` was private and is now public. Keep using it for org:h/o?":                     {approved, channelRecord{Name: "remote-work", Visibility: "public"}},
		"`remote-work` is now `rw-old`. It was private and is now public. Keep using it for org:h/o?": {approved, channelRecord{Name: "rw-old", Visibility: "public"}},
		"`remote-work` was private and is now private, shared within the organization. Keep using it for org:h/o?": {
			approved, channelRecord{Name: "remote-work", Visibility: "private org-shared"},
		},
	} {
		if got := approvalQuestion(test.of, test.is); got != want {
			t.Errorf("the question is %q; want %q", got, want)
		}
	}
}

func TestNothingIsSavedWithoutAYes(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	const text = "routes:\n  repo:h/o/r: {workspace: T1, channel: C1}\n"
	w.config(text)
	w.store("T1", goodPair("T1"))
	c := w.session(w.root, "")
	for _, no := range []string{decline, cancel} {
		c.call(`{"repo":"h/o/r"}`)
		_, answer := c.question()
		answer(no)
		if got, failed := c.result(); got != "not approved" || failed {
			t.Errorf("the tool returns %q, failed %t", got, failed)
		}
	}
	c.call(`{"repo":"h/o/r"}`)
	_, answer := c.question()
	answer(`"error":{"code":-32602,"message":"no dialogs here"}`)
	c.fails("dialog could not be shown", "no dialogs here")
	c.call(`{"repo":"h/o/r"}`)
	_, answer = c.question()
	answer(`"result":{"action":"perhaps"}`)
	c.fails("perhaps")

	// Failures after the yes.
	c.call(`{"repo":"h/o/r"}`)
	_, answer = c.question()
	w.slack.setAnswer(func(slackCall) slackAnswer { return slackAnswer{body: `{"ok":false,"error":"channel_not_found"}`} })
	answer(accept)
	c.fails("approval was not saved", "channel_not_found")
	w.slack.setAnswer(nil)
	c.call(`{"repo":"h/o/r"}`)
	_, answer = c.question()
	dir := filepath.Join(w.root, "c", programName)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	answer(accept)
	c.fails("approval was not saved", "permission denied")
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := w.readConfig(); got != text {
		t.Errorf("config.yml is %s", got)
	}
	for change, says := range map[string]string{
		"routes:\n": "gone",
		"routes:\n  repo:h/o/r: {workspace: T1, channel: C3}\n": "another workspace or channel",
		"routes:\n  repo:h/o/r: {workspace: T3, channel: C1}\n": "another workspace or channel",
	} {
		w.config(text)
		c.call(`{"repo":"h/o/r"}`)
		_, answer = c.question()
		w.config(change)
		answer(accept)
		c.fails("approval was not saved", says)
		if got := w.readConfig(); got != change {
			t.Errorf("config.yml is %s", got)
		}
	}
}

func TestChangeWhileTheDialogIsOpen(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.config("routes:\n  repo:h/o/r: {workspace: T1, channel: C1}\n")
	w.store("T1", goodPair("T1"))
	c := w.session(w.root, "")
	c.call(`{"repo":"h/o/r"}`)
	_, answer := c.question()
	w.slack.become("C1", renamed)
	answer(accept)
	c.succeeds("approved: `C1`")
	if status, _, stderr := w.run("post", "--repo=h/o/r", "x"); status != 1 || !strings.Contains(stderr, "rw-old") {
		t.Errorf("post exits %d with %q", status, stderr)
	}
}

func TestToolFailures(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.config("routes:\n  repo:h/o/r: {workspace: T1, channel: C1}\n  repo:h/o/none: {workspace: T9, channel: C1}\n")
	w.store("T1", goodPair("T1"))
	c := w.session(w.root, "")
	c.call(`{}`)
	c.fails("CLAUDE_PROJECT_DIR")
	c.call(`{"repo":"r"}`)
	c.fails("<host>/<owner>/<repo>")
	c.call(`{"repository":"h/o/r"}`)
	c.fails("repository")
	c.call(`{"repo":"h/x/y"}`)
	c.fails("repo:h/x/y")
	if w.hubsStarted() != 0 {
		t.Error("a call without a route started a hub")
	}
	c.call(`{"repo":"h/o/none"}`)
	c.fails("no tokens are stored for workspace T9")
	for reason, says := range map[string]string{"channel_not_found": "channel_not_found", "missing_scope": "install the app again"} {
		w.slack.setAnswer(func(slackCall) slackAnswer { return slackAnswer{body: `{"ok":false,"error":"` + reason + `"}`} })
		c.call(`{"repo":"h/o/r"}`)
		c.fails(reason, says)
	}
	c = w.session(w.root, w.root)
	c.call(`{}`)
	c.fails("checkout")
}

func TestTwoSessionsShareAHub(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.config("routes:\n  repo:h/o/one: {workspace: T1, channel: C1}\n  org:h/p:\n    workspace: T2\n    channel: C2\n")
	w.store("T1", goodPair("T1"))
	w.store("T2", goodPair("T2"))
	first, second := w.checkout("one", "git@h:o/one.git"), w.checkout("two", "https://h/p/two")
	one, two := w.session(second, first), w.session(w.root, second)
	one.call(`{}`)
	question, yesOne := one.question()
	if question != "Use the Slack channel `C1`, which is private, for repo:h/o/one?" {
		t.Errorf("the first question is %q", question)
	}
	two.call(`{}`)
	question, yesTwo := two.question()
	if question != "Use the Slack channel `C2`, which is private, for org:h/p?" {
		t.Errorf("the second question is %q", question)
	}
	yesOne(accept)
	yesTwo(accept)
	one.succeeds("approved")
	two.succeeds("approved")
	parsed, err := parseConfig([]byte(w.readConfig()))
	if err != nil || !parsed.routes["repo:h/o/one"].isApproved() || !parsed.routes["org:h/p"].isApproved() {
		t.Errorf("config.yml is %s, %v", w.readConfig(), err)
	}
	if w.hubsStarted() != 1 {
		t.Errorf("%d hubs started", w.hubsStarted())
	}
}

func TestWithApproval(t *testing.T) {
	record := channelRecord{"remote-work", "private org-shared", "2026-12-18T09:30:00Z"}
	const added = "channel-approved-id: C1|channel-name: remote-work|channel-visibility: private org-shared|channel-approved: 2026-12-18T09:30:00Z"
	block := "    " + strings.ReplaceAll(added, "|", "\n    ")
	for name, test := range map[string]struct{ before, after string }{
		"no last line break": {"routes:\n  repo:h/o/r:\n    channel: C1\n    workspace: T1", "routes:\n  repo:h/o/r:\n    channel: C1\n" + block + "\n    workspace: T1"},
		"channel at the end": {"routes:\n  repo:h/o/r:\n    workspace: T1\n    channel: C1", "routes:\n  repo:h/o/r:\n    workspace: T1\n    channel: C1\n" + block},
		"CRLF": {"routes:\r\n  repo:h/o/r:\r\n    workspace: T1\r\n    channel: C1 # é\r\n",
			"routes:\r\n  repo:h/o/r:\r\n    workspace: T1\r\n    channel: C1 # é\r\n" + strings.ReplaceAll(block, "\n", "\r\n") + "\r\n"},
		"flow": {"routes: {\"repo:h/o/r\": {workspace: T1, \"channel\": 'C1'}} # é\n",
			"routes: {\"repo:h/o/r\": {workspace: T1, " + strings.ReplaceAll(added, "|", ", ") + ", \"channel\": 'C1'}} # é\n"},
		"old approval": {
			"routes:\n  repo:h/o/r:\n    channel-approved: 2026-01-01T00:00:00Z # when\n    channel-name: \"a \\\" b\" # the name\n    channel: C1\n    channel-visibility: 'public'\n    channel-approved-id: C0\n    workspace: T1\n",
			"routes:\n  repo:h/o/r:\n    channel-approved: 2026-12-18T09:30:00Z # when\n    channel-name: remote-work # the name\n    channel: C1\n    channel-visibility: private org-shared\n    channel-approved-id: C1\n    workspace: T1\n",
		},
	} {
		got, err := withApproval([]byte(test.before), route{key: "repo:H/o/r", workspace: "T1", channel: "C1"}, record)
		if err != nil || string(got) != test.after {
			t.Errorf("%s: the config is %q, %v; want %q", name, got, err, test.after)
		}
	}

	for _, name := range []string{"2026", "true", "null", "1e3", "2026-12-18", "日本語", "a, b", "-", "a: b", `q"'\`, "0x1f"} {
		for _, text := range []string{"routes:\n  org:h/o:\n    workspace: T1\n    channel: C1\n", "routes:\n  org:h/o: {workspace: T1, channel: C1}\n"} {
			odd := channelRecord{name, "public", "2026-12-18T09:30:00Z"}
			got, err := withApproval([]byte(text), route{key: "org:h/o", workspace: "T1", channel: "C1"}, odd)
			if err != nil {
				t.Errorf("the name %q fails: %v", name, err)
				continue
			}
			if parsed, err := parseConfig(got); err != nil || parsed.routes["org:h/o"].record != odd {
				t.Errorf("the name %q gives %s, %v", name, got, err)
			}
		}
	}

	// A yes to one route is none to the other.
	const shared = "routes:\n  org:h/o: &same\n    workspace: T1\n    channel: C1\n  org:h/p: *same\n"
	if got, err := withApproval([]byte(shared), route{key: "org:h/o", workspace: "T1", channel: "C1"}, record); err == nil {
		t.Errorf("a shared mapping gives %s", got)
	}
}

func TestSaveApprovalKeepsTheFilesPlace(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	path, target := filepath.Join(dir, programName, configFileName), filepath.Join(dir, "dotfiles.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("routes:\n  org:h/o: {workspace: T1, channel: C1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(target)
	if err := saveApproval(route{key: "org:h/o", workspace: "T1", channel: "C1"}, recordOf("C1")); err != nil {
		t.Fatal(err)
	}
	link, _ := os.Lstat(path)
	after, _ := os.Stat(target)
	if link.Mode()&os.ModeSymlink == 0 || os.SameFile(before, after) || after.Mode() != before.Mode() {
		t.Errorf("the link is %s and the file %s", link.Mode(), after.Mode())
	}
	if loaded, err := loadConfig(); err != nil || !loaded.routes["org:h/o"].isApproved() {
		t.Errorf("the config is %v, %v", loaded, err)
	}
}
