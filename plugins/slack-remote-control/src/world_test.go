package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The tests run this test binary as slack-remote-control: with asProgramEnv
// set, TestMain runs the program. The other variables replace the program's
// version, timeouts and intervals.
const (
	asProgramEnv    = "SLACK_REMOTE_CONTROL_TEST_PROGRAM"
	versionEnv      = "SLACK_REMOTE_CONTROL_TEST_VERSION"
	slackTimeoutEnv = "SLACK_REMOTE_CONTROL_TEST_SLACK_TIMEOUT"
	hubWaitEnv      = "SLACK_REMOTE_CONTROL_TEST_HUB_WAIT"
	formTimeoutEnv  = "SLACK_REMOTE_CONTROL_TEST_FORM_TIMEOUT"
	retryWaitEnv    = "SLACK_REMOTE_CONTROL_TEST_RETRY_WAIT"
	pingIntervalEnv = "SLACK_REMOTE_CONTROL_TEST_PING_INTERVAL"
	pingTimeoutEnv  = "SLACK_REMOTE_CONTROL_TEST_PING_TIMEOUT"
	finalWaitEnv    = "SLACK_REMOTE_CONTROL_TEST_FINAL_WAIT"
	deliveryWaitEnv = "SLACK_REMOTE_CONTROL_TEST_DELIVERY_WAIT"
)

func TestMain(m *testing.M) {
	if os.Getenv(asProgramEnv) == "" {
		os.Exit(m.Run())
	}
	if set := os.Getenv(versionEnv); set != "" {
		version = set
	}
	for name, target := range map[string]*time.Duration{
		slackTimeoutEnv: &slackTimeout, hubWaitEnv: &hubWait, formTimeoutEnv: &formTimeout,
		retryWaitEnv: &retryWait, pingIntervalEnv: &pingInterval, pingTimeoutEnv: &pingTimeout,
		finalWaitEnv: &finalWait, deliveryWaitEnv: &deliveryWait,
	} {
		if set, err := time.ParseDuration(os.Getenv(name)); err == nil {
			*target = set
		}
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const patience = 20 * time.Second

func eventually(t *testing.T, what string, holds func() bool) {
	t.Helper()
	for end := time.Now().Add(patience); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if holds() {
			return
		}
	}
	t.Fatalf("timed out waiting until %s", what)
}

type slackCall struct {
	method  string
	token   string
	channel string
	text    string
	thread  string // of a chat.postMessage
	ts      string // of the message that a chat.update rewrites
	blocks  string // as JSON
	posted  string // the ts of the message that a chat.postMessage makes
}

// stubChannel is what the stub says about a channel.
type stubChannel struct {
	name                                string
	isPrivate, isExtShared, isOrgShared bool
}

// slackAnswer is what the stub answers a call with. Its zero value is success.
type slackAnswer struct {
	status     int
	retryAfter string
	body       string
}

// slackStub stands in for Slack. It refuses a token that contains "bad", and
// names the workspace after the last dash of a token.
type slackStub struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []slackCall
	answer func(slackCall) slackAnswer // runs before the default answer

	// The channels that are not private ones named by their ID.
	channels map[string]stubChannel
	date     time.Time // of every answer; the clock's when zero

	messages map[string][]string // each channel's messages as JSON, oldest first
	sockets  map[*websocket.Conn]string
	noHello  bool // a new socket gets no hello
	noPong   bool // pings get no answer
	sent     int  // envelopes sent
	acks     []string
}

func newSlackStub(t *testing.T) *slackStub {
	stub := &slackStub{channels: map[string]stubChannel{}, messages: map[string][]string{}, sockets: map[*websocket.Conn]string{}}
	stub.Server = httptest.NewServer(stub)
	t.Cleanup(stub.Close)
	return stub
}

func (s *slackStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if team, found := strings.CutPrefix(r.URL.Path, "/socket/"); found {
		s.serveSocket(w, r, team)
		return
	}
	var arguments struct {
		Channel, Text string
		Thread        string `json:"thread_ts"`
		TS            string
		Blocks        json.RawMessage
	}
	if strings.Contains(r.URL.Path, "/conversations.") {
		arguments.Channel = r.PostFormValue("channel") // empty with a JSON body
	} else {
		_ = json.NewDecoder(r.Body).Decode(&arguments)
	}
	call := slackCall{
		strings.TrimPrefix(r.URL.Path, "/api/"), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
		arguments.Channel, arguments.Text, arguments.Thread, arguments.TS, string(arguments.Blocks), "",
	}
	s.mu.Lock()
	ts := strconv.Itoa(len(s.calls)+1) + ".0"
	if call.method == "chat.postMessage" {
		call.posted = ts
	}
	s.calls = append(s.calls, call)
	answer := s.answer
	s.mu.Unlock()
	if call.ts != "" {
		ts = call.ts
	}
	var given slackAnswer
	if answer != nil {
		given = answer(call)
	}
	s.mu.Lock()
	date := s.date
	s.mu.Unlock()
	if !date.IsZero() {
		w.Header().Set("Date", date.UTC().Format(http.TimeFormat))
	}
	if given.retryAfter != "" {
		w.Header().Set("Retry-After", given.retryAfter)
	}
	if given.status != 0 {
		w.WriteHeader(given.status)
	}
	team := call.token[strings.LastIndex(call.token, "-")+1:]
	body := map[string]any{"ok": true, "team_id": team, "team": "Team " + team, "channel": call.channel, "ts": ts}
	switch call.method {
	case "apps.connections.open":
		body["url"] = "ws" + strings.TrimPrefix(s.URL, "http") + "/socket/" + team + "?ticket=" + call.token
	case "conversations.info":
		body = s.info(call.channel)
	case "conversations.replies":
		body = s.page(call.channel, r.PostFormValue("ts"), r.PostFormValue("cursor"))
	}
	if strings.Contains(call.token, "bad") {
		body = map[string]any{"ok": false, "error": "invalid_auth"}
	}
	if given.body != "" {
		_, _ = io.WriteString(w, given.body)
		return
	}
	_, _ = io.WriteString(w, plainJSON(body))
}

// plainJSON encodes value and keeps the stub's messages as they are, which
// json.Marshal would escape for HTML.
func plainJSON(value any) string {
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return text.String()
}

// info answers conversations.info.
func (s *slackStub) info(channel string) map[string]any {
	if channel == "" {
		return map[string]any{"ok": false, "error": "channel_not_found"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	is, set := s.channels[channel]
	if !set {
		is = stubChannel{name: channel, isPrivate: true}
	}
	return map[string]any{"ok": true, "channel": map[string]any{
		"id": channel, "name": is.name, "is_private": is.isPrivate, "is_ext_shared": is.isExtShared, "is_org_shared": is.isOrgShared,
	}}
}

// become changes what a channel is.
func (s *slackStub) become(channel string, is stubChannel) {
	s.change(func() { s.channels[channel] = is })
}

// page answers conversations.replies with two messages at a time, the root
// message first.
func (s *slackStub) page(channel, threadTS, cursor string) map[string]any {
	if channel == "" || threadTS == "" {
		return map[string]any{"ok": false, "error": "invalid_arguments"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	thread := []json.RawMessage{json.RawMessage(`{"type":"message","text":"the root","ts":"` + threadTS + `","thread_ts":"` + threadTS + `"}`)}
	for _, message := range s.messages[channel] {
		if strings.Contains(message, `"thread_ts": "`+threadTS+`"`) {
			thread = append(thread, json.RawMessage(message))
		}
	}
	from, _ := strconv.Atoi(cursor)
	to := min(from+2, len(thread))
	body := map[string]any{"ok": true, "messages": thread[from:to]}
	if to < len(thread) {
		body["response_metadata"] = map[string]string{"next_cursor": strconv.Itoa(to)}
	}
	return body
}

// serveSocket is one Socket Mode connection of a workspace.
func (s *slackStub) serveSocket(w http.ResponseWriter, r *http.Request, team string) {
	socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{OnPingReceived: func(context.Context, []byte) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.noPong
	}})
	if err != nil {
		return
	}
	defer socket.CloseNow()
	s.mu.Lock()
	s.sockets[socket] = team
	noHello := s.noHello
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.sockets, socket)
	}()
	if !noHello {
		socket.Write(context.Background(), websocket.MessageText, []byte(`{"type":"hello"}`))
	}
	for {
		_, data, err := socket.Read(context.Background())
		if err != nil {
			return
		}
		var ack struct {
			ID string `json:"envelope_id"`
		}
		_ = json.Unmarshal(data, &ack)
		s.mu.Lock()
		s.acks = append(s.acks, ack.ID)
		s.mu.Unlock()
	}
}

// change runs a change to the stub's fields under its lock.
func (s *slackStub) change(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

// socketsOf returns a workspace's open connections.
func (s *slackStub) socketsOf(team string) []*websocket.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	var open []*websocket.Conn
	for socket, of := range s.sockets {
		if of == team {
			open = append(open, socket)
		}
	}
	return open
}

func (s *slackStub) sendAll(team, text string) {
	for _, socket := range s.socketsOf(team) {
		socket.Write(context.Background(), websocket.MessageText, []byte(text))
	}
}

// deliver sends a message to a workspace's connections as an event.
func (s *slackStub) deliver(team, message string) {
	s.mu.Lock()
	s.sent++
	id := "envelope-" + strconv.Itoa(s.sent)
	s.mu.Unlock()
	s.sendAll(team, `{"type":"events_api","envelope_id":"`+id+`","payload":{"team_id":"`+team+`","event":`+message+`}}`)
}

// interact sends the payload of an interaction to a workspace's connections.
func (s *slackStub) interact(team, payload string) (envelopeID string) {
	s.mu.Lock()
	s.sent++
	id := "envelope-" + strconv.Itoa(s.sent)
	s.mu.Unlock()
	s.sendAll(team, `{"type":"interactive","envelope_id":"`+id+`","payload":`+payload+`}`)
	return id
}

func (s *slackStub) acknowledged(envelopeID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.acks, envelopeID)
}

// say stores a message in a channel's history and delivers it.
func (s *slackStub) say(team, channel, message string) {
	s.change(func() { s.messages[channel] = append(s.messages[channel], message) })
	s.deliver(team, message)
}

// reply is a reply a person makes. Its odd spacing and key are for checks that
// the hub passes it on as it is.
func reply(channel, threadTS, ts, text string, more ...string) string {
	return `{"type": "message",  "channel": "` + channel + `", "thread_ts": "` + threadTS + `", "ts": "` + ts +
		`", "text": "` + text + `", "odd": [1.50, "<&>"]` + strings.Join(more, "") + `}`
}

func (s *slackStub) setAnswer(answer func(slackCall) slackAnswer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = answer
}

func (s *slackStub) made(method string) []slackCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var made []slackCall
	for _, call := range s.calls {
		if call.method == method {
			made = append(made, call)
		}
	}
	return made
}

func (s *slackStub) texts() string {
	var texts []string
	for _, call := range s.made("chat.postMessage") {
		texts = append(texts, call.text)
	}
	return strings.Join(texts, " ")
}

// world is one person's directories and the Slack they reach.
type world struct {
	t       *testing.T
	slack   *slackStub
	root    string
	state   string
	environ []string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	// t.TempDir is too long for a socket's path on macOS.
	root, err := os.MkdirTemp("", "src")
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, slack: newSlackStub(t), root: root, state: filepath.Join(root, "s", programName)}
	w.environ = append(os.Environ(),
		asProgramEnv+"=1", "HOME="+root, "XDG_CONFIG_HOME="+filepath.Join(root, "c"),
		"XDG_STATE_HOME="+filepath.Join(root, "s"), slackAPIEnv+"="+w.slack.URL+"/api",
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(root), retryWaitEnv+"=20ms", enabledEnv+"=")
	for _, dir := range []string{w.state, filepath.Join(root, "c", programName)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		// A hub that has just taken the lock has not logged its process ID yet, and
		// to kill 0 is to kill the tests' own process group.
		for end := time.Now().Add(patience); w.hubRunning() && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if pid := w.hubPID(); pid != 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		_ = os.RemoveAll(root)
	})
	return w
}

func (w *world) set(name, value string) { w.environ = append(w.environ, name+"="+value) }

func (w *world) unset(name string) {
	w.environ = slices.DeleteFunc(w.environ, func(setting string) bool { return strings.HasPrefix(setting, name+"=") })
}

// checkout returns a git repository of the name given, with remote as its
// origin when it is new.
func (w *world) checkout(name, remote string) string {
	w.t.Helper()
	dir := filepath.Join(w.root, name)
	if _, err := os.Stat(dir); err == nil {
		return dir
	}
	for _, args := range [][]string{{"init", "-q", dir}, {"-C", dir, "remote", "add", "origin", remote}} {
		command := exec.Command("git", args...)
		command.Env = w.environ
		if output, err := command.CombinedOutput(); err != nil {
			w.t.Fatalf("git %v: %s", args, output)
		}
	}
	return dir
}

func (w *world) config(text string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.root, "c", programName, configFileName), []byte(text), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) readConfig() string {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.root, "c", programName, configFileName))
	if err != nil {
		w.t.Fatal(err)
	}
	return string(data)
}

// recordOf is the approved record of a channel as the stub has it by default,
// from before every message of the tests.
func recordOf(channel string) channelRecord {
	return channelRecord{Name: channel, Visibility: "private", At: "1970-01-01T00:00:00Z"}
}

// approvedRoute is the value of a route in config.yml.
func approvedRoute(workspace, channel string) string {
	record := recordOf(channel)
	return "{workspace: " + workspace + ", channel: " + channel + ", channel-approved-id: " + channel + ", channel-name: " + record.Name +
		", channel-visibility: " + record.Visibility + ", channel-approved: " + record.At + "}"
}

// routed writes a config that routes h/o/<channel> for each channel to the
// workspace, approved, and stores a pair for it.
func (w *world) routed(workspace string, pair tokenPair, idle string, channels ...string) {
	w.t.Helper()
	text := "idle-timeout: " + idle + "\nroutes:\n"
	for _, channel := range channels {
		text += "  repo:h/o/" + channel + ": " + approvedRoute(workspace, channel) + "\n"
	}
	w.config(text)
	w.store(workspace, pair)
}

func (w *world) store(workspace string, pair tokenPair) {
	w.t.Helper()
	if err := storeTokens(w.state, workspace, pair); err != nil {
		w.t.Fatal(err)
	}
}

func goodPair(workspace string) tokenPair {
	return tokenPair{App: "xapp-good-" + workspace, Bot: "xoxb-good-" + workspace}
}

type process struct {
	*exec.Cmd
	out, err bytes.Buffer
	done     chan struct{}
}

func (w *world) start(args ...string) *process {
	w.t.Helper()
	p := &process{Cmd: exec.Command(os.Args[0], args...), done: make(chan struct{})}
	p.Env, p.Dir, p.Stdout, p.Stderr = w.environ, w.root, &p.out, &p.err
	// A group of its own lets a test kill the client's whole group.
	p.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.Start(); err != nil {
		w.t.Fatal(err)
	}
	go func() {
		_ = p.Wait()
		close(p.done)
	}()
	w.t.Cleanup(func() { _ = p.Process.Kill(); <-p.done })
	return p
}

// ended waits for the process and returns its status and output.
func (p *process) ended(t *testing.T) (status int, stdout, stderr string) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(patience):
		t.Fatalf("%v did not end", p.Args[1:])
	}
	return p.ProcessState.ExitCode(), p.out.String(), p.err.String()
}

func (w *world) run(args ...string) (status int, stdout, stderr string) {
	w.t.Helper()
	return w.start(args...).ended(w.t)
}

func (w *world) post(channel, text string) {
	w.t.Helper()
	status, stdout, stderr := w.run("post", "--repo=h/o/"+channel, text)
	if status != 0 || !regexp.MustCompile(`^posted `+channel+` \d+\.0\n$`).MatchString(stdout) {
		w.t.Fatalf("post exits %d, printing %q and %q", status, stdout, stderr)
	}
}

// startHub starts a hub that no client started.
func (w *world) startHub() *process {
	w.t.Helper()
	p := &process{Cmd: exec.Command(os.Args[0], hubSubcommand), done: make(chan struct{})}
	p.Env, p.Stderr = w.environ, &p.err
	stdout, err := p.StdoutPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	if err := p.Start(); err != nil {
		w.t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	go func() {
		_ = p.Wait()
		close(p.done)
	}()
	w.t.Cleanup(func() { _ = p.Process.Kill(); <-p.done })
	if line != hubReady+"\n" {
		w.t.Fatalf("the hub says %q", line)
	}
	return p
}

func (w *world) log() string {
	data, _ := os.ReadFile(filepath.Join(w.state, hubLogName))
	return string(data)
}

func (w *world) hubsStarted() int { return strings.Count(w.log(), " started\n") }

func (w *world) hubPID() int {
	started := regexp.MustCompile(`\[(\d+)\] hub \S+ started`).FindAllStringSubmatch(w.log(), -1)
	if len(started) == 0 {
		return 0
	}
	pid, _ := strconv.Atoi(started[len(started)-1][1])
	return pid
}

// hubRunning reports whether a hub holds the lock.
func (w *world) hubRunning() bool {
	lock, err := lockFile(filepath.Join(w.state, hubLockName), false)
	if err != nil {
		return true
	}
	_ = lock.Close()
	return false
}

func (w *world) dial(context.Context, string, string) (net.Conn, error) {
	return net.Dial("unix", filepath.Join(w.state, socketFileName))
}

// clientOver returns a client whose requests all go over connection.
func clientOver(connection net.Conn) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return connection, nil },
	}}
}

func postBody(workspace, channel, text string) string {
	record := recordOf(channel)
	body, _ := json.Marshal(hubRequest{Op: opPost, Workspace: workspace, Channel: channel, Approved: &record, Text: text})
	return string(body)
}

// request speaks to the hub as a client other than this program does.
func (w *world) request(client *http.Client, method, path, speaks, body string) (*http.Response, string) {
	w.t.Helper()
	if client == nil {
		client = &http.Client{Transport: &http.Transport{DialContext: w.dial, DisableKeepAlives: true}}
	}
	request, err := http.NewRequest(method, "http://hub"+path, strings.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	if speaks != "" {
		request.Header.Set(protocolHeader, speaks)
	}
	response, err := client.Do(request)
	if err != nil {
		w.t.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		w.t.Fatal(err)
	}
	return response, string(answer)
}

// wantCode checks a failure's status, code and body shape, and returns its
// message.
func wantCode(t *testing.T, response *http.Response, body, code string) string {
	t.Helper()
	var failed map[string]map[string]string
	if err := json.Unmarshal([]byte(body), &failed); err != nil {
		t.Fatalf("the body %q is no error: %v", body, err)
	}
	inner := failed["error"]
	if response.StatusCode != codeStatus[code] || inner["code"] != code || inner["message"] == "" || len(inner) != 2 || len(failed) != 1 {
		t.Errorf("the answer is %d %s; want %s", response.StatusCode, body, code)
	}
	if kind := response.Header.Get("Content-Type"); kind != "application/json" {
		t.Errorf("the content type is %s", kind)
	}
	return inner["message"]
}
