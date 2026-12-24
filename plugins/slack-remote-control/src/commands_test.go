package main

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// safeBuffer is a process's output that a test reads while the process runs.
type safeBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *safeBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(data)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// openForm starts `tokens` and returns the form's address.
func (w *world) openForm() (p *exec.Cmd, output *safeBuffer, address string) {
	w.t.Helper()
	output = &safeBuffer{}
	p = exec.Command(os.Args[0], "tokens")
	p.Env, p.Stdout, p.Stderr = w.environ, output, output
	if err := p.Start(); err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = p.Process.Kill() })
	pattern := regexp.MustCompile(`^form (http://127\.0\.0\.1:\d+/[0-9a-f]{32})\n`)
	eventually(w.t, "the form's address is printed", func() bool { return pattern.MatchString(output.String()) })
	return p, output, pattern.FindStringSubmatch(output.String())[1]
}

func save(t *testing.T, address, bot, app string) string {
	t.Helper()
	response, err := http.PostForm(address, url.Values{"bot-token": {bot}, "app-token": {app}})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	page, _ := io.ReadAll(response.Body)
	if strings.Contains(string(page), "xoxb-good") || strings.Contains(string(page), "xapp-good") {
		t.Error("the page shows a token")
	}
	return string(page)
}

func TestConnectFromNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.store("T7", goodPair("T7"))
	tokensPath := filepath.Join(w.state, tokensFileName)
	before, _ := os.ReadFile(tokensPath)
	command, output, address := w.openForm()

	response, err := http.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || strings.Count(string(page), `type="password"`) != 2 || !strings.Contains(string(page), "Save") {
		t.Errorf("the form is %d %s", response.StatusCode, page)
	}
	for _, other := range []string{"/", "/" + strings.Repeat("0", 32), "/" + filepath.Base(address) + "/"} {
		elsewhere, _ := url.Parse(address)
		elsewhere.Path = other
		response, err := http.Get(elsewhere.String())
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 404 {
			t.Errorf("%s gives %d", other, response.StatusCode)
		}
	}

	if page := save(t, address, "xoxb-bad-T1", "xapp-good-T1"); !strings.Contains(page, "The bot token failed: invalid_auth") || !strings.Contains(page, "<form") || strings.Contains(page, "app-level token failed") {
		t.Errorf("a refused bot token shows %s", page)
	}
	if page := save(t, address, "xoxb-good-T1", "xapp-bad-T1"); !strings.Contains(page, "The app-level token failed: invalid_auth") {
		t.Errorf("a refused app-level token shows %s", page)
	}
	if after, _ := os.ReadFile(tokensPath); string(after) != string(before) {
		t.Error("a refused Save changed the tokens file")
	}
	if page := save(t, address, "xoxb-good-T1", " xapp-good-T1\n"); !strings.Contains(page, "are stored") {
		t.Errorf("a good Save shows %s", page)
	}
	if err := command.Wait(); err != nil {
		t.Errorf("tokens fails: %v", err)
	}
	if want := "form " + address + "\nworkspace T1 Team T1\n"; output.String() != want {
		t.Errorf("tokens prints %q; want %q", output, want)
	}
	pairs, err := loadTokens(w.state)
	if err != nil || pairs["T1"] != goodPair("T1") || pairs["T7"] != goodPair("T7") {
		t.Errorf("the pairs are %v, %v", pairs, err)
	}
	if w.hubsStarted() != 0 {
		t.Error("tokens started a hub")
	}
	if _, err := os.Stat(filepath.Join(w.root, "c", programName, configFileName)); err == nil {
		t.Error("tokens wrote config.yml")
	}

	w.config("routes:\n  org:h/o: " + approvedRoute("T1", "C1") + "\n")
	w.post("C1", "hello")
	if got := w.slack.made("chat.postMessage"); len(got) != 1 ||
		got[0] != (slackCall{method: "chat.postMessage", token: "xoxb-good-T1", channel: "C1", text: "hello", posted: got[0].posted}) {
		t.Errorf("Slack got %v", got)
	}
}

func TestNewTokensReachTheNextPost(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.routed("T1", goodPair("T1"), "5m", "C1")
	w.post("C1", "old")
	command, _, address := w.openForm()
	save(t, address, "xoxb-good2-T1", "xapp-good2-T1")
	w.post("C1", "new")
	if err := command.Wait(); err != nil {
		t.Errorf("tokens fails: %v", err)
	}
	if posts := w.slack.made("chat.postMessage"); len(posts) != 2 || posts[1].token != "xoxb-good2-T1" {
		t.Errorf("Slack got %v", posts)
	}
	if w.hubsStarted() != 2 {
		t.Errorf("%d hubs started", w.hubsStarted())
	}
}

func TestFormTimesOut(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set(formTimeoutEnv, "100ms")
	status, _, stderr := w.run("tokens")
	if status != 3 || !strings.HasPrefix(stderr, "slack-remote-control: ") {
		t.Errorf("tokens exits %d with %q", status, stderr)
	}
}

func TestPostFindsTheRepository(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.config("routes:\n  repo:h/o/r: " + approvedRoute("T1", "C1") + "\n")
	w.store("T1", goodPair("T1"))
	w.set(projectDirEnv, "/nowhere") // Only the session server reads it.
	inCheckout := func(args ...string) (int, string, string) {
		p := &process{Cmd: exec.Command(os.Args[0], args...)}
		p.Env, p.Dir, p.Stdout, p.Stderr = w.environ, filepath.Join(w.root, "checkout"), &p.out, &p.err
		_ = p.Run()
		return p.ProcessState.ExitCode(), p.out.String(), p.err.String()
	}
	git := func(args ...string) {
		t.Helper()
		command := exec.Command("git", args...)
		command.Env, command.Dir = w.environ, filepath.Join(w.root, "checkout")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, output)
		}
	}
	wantFailure := func(says string) {
		t.Helper()
		status, _, stderr := inCheckout("post", "x")
		if status != 1 || !strings.Contains(stderr, says) || strings.Count(stderr, "\n") != 1 {
			t.Errorf("post exits %d with %q; want it to say %q", status, stderr, says)
		}
	}
	if err := os.Mkdir(filepath.Join(w.root, "checkout"), 0o700); err != nil {
		t.Fatal(err)
	}
	wantFailure("checkout")
	git("init", "-q")
	wantFailure("origin")
	git("remote", "add", "origin", "/srv/r.git")
	wantFailure("origin")
	git("remote", "set-url", "origin", "https://h/o/unrouted")
	wantFailure("repo:h/o/unrouted")
	for _, remote := range []string{"git@h:o/r", "ssh://git@h/o/r", "https://h/o/r"} {
		for _, suffix := range []string{"", ".git"} {
			git("remote", "set-url", "origin", remote+suffix)
			if status, stdout, stderr := inCheckout("post", "x"); status != 0 || !strings.HasPrefix(stdout, "posted C1 ") {
				t.Errorf("with origin %s post exits %d: %s", remote+suffix, status, stderr)
			}
		}
	}
}

func TestUsageFailures(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for _, args := range [][]string{
		{}, {"dance"}, {"post"}, {"post", "a", "b"}, {"post", ""}, {"post", "--repo=", "x"}, {"post", "--repo=o/r", "x"},
		{"post", "--what", "x"}, {"tokens", "xoxb-1"}, {"app-link"}, {"app-link", ""},
		{"app-link", strings.Repeat("n", 36)}, {"app-link", "a", "b"}, {"hub", "x"}, {"post", "--repo=h/o/r", "x"},
		{"session", "x"}, {"test", "x"}, {"test", "--repo=o/r"}, {"test", "--repo=h/o/r"}, {"test"},
	} {
		status, stdout, stderr := w.run(args...)
		if status != 1 || stdout != "" || !strings.HasPrefix(stderr, "slack-remote-control: ") || strings.Count(stderr, "\n") != 1 {
			t.Errorf("%v exits %d, printing %q and %q", args, status, stdout, stderr)
		}
	}
}
