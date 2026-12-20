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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The tests run this test binary as slack-remote-control: with asProgramEnv
// set, TestMain runs the program. The other variables replace the program's
// version and timeouts.
const (
	asProgramEnv    = "SLACK_REMOTE_CONTROL_TEST_PROGRAM"
	versionEnv      = "SLACK_REMOTE_CONTROL_TEST_VERSION"
	slackTimeoutEnv = "SLACK_REMOTE_CONTROL_TEST_SLACK_TIMEOUT"
	hubWaitEnv      = "SLACK_REMOTE_CONTROL_TEST_HUB_WAIT"
	formTimeoutEnv  = "SLACK_REMOTE_CONTROL_TEST_FORM_TIMEOUT"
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
}

// slackAnswer is what the stub answers a call with. Its zero value is success.
type slackAnswer struct {
	status     int
	retryAfter string
	body       string
}

// slackStub stands in for Slack. It refuses a token that contains "bad", and
// names the workspace after the last dash of a bot token.
type slackStub struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []slackCall
	answer func(slackCall) slackAnswer // runs before the default answer
}

func newSlackStub(t *testing.T) *slackStub {
	stub := &slackStub{}
	stub.Server = httptest.NewServer(stub)
	t.Cleanup(stub.Close)
	return stub
}

func (s *slackStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var arguments struct{ Channel, Text string }
	_ = json.NewDecoder(r.Body).Decode(&arguments)
	call := slackCall{
		strings.TrimPrefix(r.URL.Path, "/api/"), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
		arguments.Channel, arguments.Text,
	}
	s.mu.Lock()
	s.calls = append(s.calls, call)
	count, answer := len(s.calls), s.answer
	s.mu.Unlock()
	var given slackAnswer
	if answer != nil {
		given = answer(call)
	}
	if given.retryAfter != "" {
		w.Header().Set("Retry-After", given.retryAfter)
	}
	if given.status != 0 {
		w.WriteHeader(given.status)
	}
	team := call.token[strings.LastIndex(call.token, "-")+1:]
	body := map[string]any{"ok": true, "team_id": team, "team": "Team " + team, "channel": call.channel, "ts": strconv.Itoa(count) + ".0"}
	if strings.Contains(call.token, "bad") {
		body = map[string]any{"ok": false, "error": "invalid_auth"}
	}
	if given.body != "" {
		_, _ = io.WriteString(w, given.body)
		return
	}
	_ = json.NewEncoder(w).Encode(body)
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
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(root))
	for _, dir := range []string{w.state, filepath.Join(root, "c", programName)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if w.hubRunning() {
			_ = syscall.Kill(w.hubPID(), syscall.SIGKILL)
		}
		_ = os.RemoveAll(root)
	})
	return w
}

func (w *world) set(name, value string) { w.environ = append(w.environ, name+"="+value) }

func (w *world) config(text string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.root, "c", programName, configFileName), []byte(text), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// routed writes a config that routes h/o/<channel> for each channel to the
// workspace, and stores a pair for it.
func (w *world) routed(workspace string, pair tokenPair, idle string, channels ...string) {
	w.t.Helper()
	text := "idle-timeout: " + idle + "\nroutes:\n"
	for _, channel := range channels {
		text += "  repo:h/o/" + channel + ": {workspace: " + workspace + ", channel: " + channel + "}\n"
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
	body, _ := json.Marshal(hubRequest{opPost, workspace, channel, text})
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
