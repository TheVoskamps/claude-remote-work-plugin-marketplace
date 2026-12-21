package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestParseConfig(t *testing.T) {
	parsed, err := parseConfig([]byte(`
idle-timeout: 90s
routes:
  repo:github.com/TheVoskamps/Market:
    workspace: T1  # thevoskamps
    channel: C1
    channel-approved-id: C1
    channel-name: 2026
    channel-visibility: private external-shared
    channel-approved: 2026-12-18T09:30:00Z
  org:github.com/thevoskamps:
    workspace: T1
    channel: C2
`))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.idleTimeout != 90*time.Second {
		t.Errorf("idle timeout is %s", parsed.idleTimeout)
	}
	for repo, want := range map[repository]route{
		{"GitHub.com", "thevoskamps", "MARKET"}: {
			"repo:github.com/TheVoskamps/Market", "T1", "C1", "C1",
			channelRecord{"2026", "private external-shared", "2026-12-18T09:30:00Z"},
		},
		{"github.com", "TheVoskamps", "other"}: {"org:github.com/thevoskamps", "T1", "C2", "", channelRecord{}},
	} {
		if got, err := parsed.routeFor(repo); err != nil || got != want || got.isApproved() != (want.approvedID != "") {
			t.Errorf("route for %v is %v, %v; want %v", repo, got, err, want)
		}
	}
	if _, err := parsed.routeFor(repository{"github.com", "else", "market"}); err == nil {
		t.Error("a repository without a route has one")
	}
}

func TestConfigDefaults(t *testing.T) {
	for _, text := range []string{"", "# nothing yet\n", "routes:\n"} {
		parsed, err := parseConfig([]byte(text))
		if err != nil || parsed.idleTimeout != 5*time.Minute || len(parsed.routes) != 0 {
			t.Errorf("%q parses to %+v, %v", text, parsed, err)
		}
	}
	if slackTimeout != 10*time.Second || hubWait != 15*time.Second || formTimeout != time.Hour {
		t.Error("a timeout has another default than specified")
	}
	if pingInterval != 30*time.Second || pingTimeout != 10*time.Second {
		t.Error("the pings have other times than specified")
	}
}

func TestBackoff(t *testing.T) {
	var retry backoff
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60, 60} {
		if got := retry.next(&slackRefusal{"fatal_error"}); got != want*time.Second {
			t.Errorf("wait %d is %s; want %ds", i, got, want)
		}
	}
	if got := retry.next(&slackRateLimit{7 * time.Second}); got != 7*time.Second {
		t.Errorf("a rate limit of 7s waits %s", got)
	}
}

func TestCompareTS(t *testing.T) {
	ordered := []string{"9.000002", "10.000001", "10.000010", "1700000000.000000", "1700000000.000001"}
	for i, a := range ordered {
		for j, b := range ordered {
			if got := compareTS(a, b); (got < 0) != (i < j) || (got > 0) != (i > j) {
				t.Errorf("comparing %s with %s gives %d", a, b, got)
			}
		}
	}
}

func TestConfigErrorsNameTheKey(t *testing.T) {
	const entry = "routes:\n  repo:h/o/r:\n"
	for text, want := range map[string]string{
		"idle-timout: 5m":                    "idle-timout",
		"idle-timeout: soon":                 "idle-timeout",
		"idle-timeout: 5":                    "idle-timeout",
		"idle-timeout: -5m":                  "idle-timeout",
		"idle-timeout:":                      "idle-timeout",
		"idle-timeout: 1m\nidle-timeout: 2m": "idle-timeout",
		entry + "    workspace: T1":          "repo:h/o/r",
		entry + "    channel: C1":            "repo:h/o/r",
		entry + "    workspace: T1\n    channel: C1\n    extra: x":                 "extra",
		entry + "    workspace: T1\n    channel: C1\n    channel-visibility: open": "channel-visibility",
		entry + "    workspace: T1\n    channel: C1\n    channel-approved: soon":   "channel-approved",
		"routes:\n  github.com/o/r:\n    workspace: T1\n    channel: C1":           "github.com/o/r",
		"routes:\n  org:h/o/r:\n    workspace: T1\n    channel: C1":                "org:h/o/r",
		"routes: []": "routes",
	} {
		if _, err := parseConfig([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q fails with %v; want it to name %s", text, err, want)
		}
	}
	twice := "routes:\n  org:h/o: {workspace: T1, channel: C1}\n  org:H/O: {workspace: T1, channel: C1}"
	if _, err := parseConfig([]byte(twice)); err == nil {
		t.Error("two keys that differ only in case are accepted")
	}
}

func TestDirectories(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, unset := range []string{"", "relative"} {
		t.Setenv("XDG_CONFIG_HOME", unset)
		t.Setenv("XDG_STATE_HOME", unset)
		if got, _ := configPath(); got != filepath.Join(home, ".config/slack-remote-control/config.yml") {
			t.Errorf("config path is %s", got)
		}
		if got, _ := stateDir(); got != filepath.Join(home, ".local/state/slack-remote-control") {
			t.Errorf("state directory is %s", got)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "c"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "s"))
	if got, _ := configPath(); got != filepath.Join(home, "c/slack-remote-control/config.yml") {
		t.Errorf("config path is %s", got)
	}
	if got, _ := stateDir(); got != filepath.Join(home, "s/slack-remote-control") {
		t.Errorf("state directory is %s", got)
	}
}

func TestStoreTokens(t *testing.T) {
	dir := t.TempDir()
	var stored sync.WaitGroup
	for _, workspace := range []string{"T1", "T2", "T3", "T4"} {
		stored.Go(func() {
			if err := storeTokens(dir, workspace, tokenPair{"xapp-" + workspace, "xoxb-" + workspace}); err != nil {
				t.Error(err)
			}
		})
	}
	stored.Wait()
	before, _ := os.Stat(filepath.Join(dir, tokensFileName))
	if err := storeTokens(dir, "T2", tokenPair{"xapp-new", "xoxb-new"}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(filepath.Join(dir, tokensFileName))
	if os.SameFile(before, after) {
		t.Error("the file was written in place, not replaced")
	}
	if after.Mode().Perm() != 0o600 {
		t.Errorf("the mode is %o", after.Mode().Perm())
	}
	pairs, err := loadTokens(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 4 || pairs["T2"].Bot != "xoxb-new" || pairs["T1"].App != "xapp-T1" {
		t.Errorf("the pairs are %v", pairs)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, tokensFileName+".*")); len(left) != 1 {
		t.Errorf("only the lock may stay beside the file, found %v", left)
	}
}

func TestTokensFileRefusals(t *testing.T) {
	const secret = "xoxb-secret"
	dir := t.TempDir()
	path := filepath.Join(dir, tokensFileName)
	const good = "schema-version: 1\nworkspaces:\n  T1:\n    app-token: xapp-1\n    bot-token: " + secret + "\n"
	for name, test := range map[string]struct {
		text string
		mode os.FileMode
		want string
	}{
		"group-readable": {good, 0o640, "0640"},
		"world-readable": {good, 0o604, "0604"},
		"schema":         {strings.Replace(good, "1", "2", 1), 0o600, "schema-version"},
		"no schema":      {"workspaces:\n", 0o600, "schema-version"},
		"not YAML":       {good + "  " + secret + ": [", 0o600, "YAML"},
		"half a pair":    {"schema-version: 1\nworkspaces:\n  T1:\n    bot-token: " + secret, 0o600, "T1"},
	} {
		if err := os.WriteFile(path, []byte(test.text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, test.mode); err != nil {
			t.Fatal(err)
		}
		_, err := loadTokens(dir)
		if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error is %v; want it to name %s", name, err, test.want)
		}
	}
	if err := os.WriteFile(path, []byte("schema-version: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := storeTokens(dir, "T1", tokenPair{"a", "b"}); err == nil {
		t.Error("a file that does not parse was replaced")
	}
}

func TestCompareVersions(t *testing.T) {
	ordered := []string{"0.9.0", "0.10.0-alpha", "0.10.0-alpha.1", "0.10.0-beta", "0.10.0-rc.2", "0.10.0-rc.10", "0.10.0", "0.10.1", "1.0.0"}
	for i, a := range ordered {
		for j, b := range ordered {
			got := compareVersions(a, b)
			if (got < 0) != (i < j) || (got > 0) != (i > j) {
				t.Errorf("comparing %s with %s gives %d", a, b, got)
			}
		}
	}
	if compareVersions("1.0.0+a", "1.0.0+b") != 0 {
		t.Error("build metadata counts")
	}
}

func TestParseRemote(t *testing.T) {
	want := repository{"github.com", "TheVoskamps", "my.repo"}
	for _, remote := range []string{
		"git@github.com:TheVoskamps/my.repo",
		"ssh://git@github.com/TheVoskamps/my.repo",
		"https://github.com/TheVoskamps/my.repo",
	} {
		for _, suffix := range []string{"", ".git"} {
			if got, err := parseRemote(remote + suffix); err != nil || got != want {
				t.Errorf("%s names %v, %v", remote+suffix, got, err)
			}
		}
	}
	for _, remote := range []string{
		"/srv/repo.git", "http://github.com/o/r", "https://github.com/o", "https://gitlab.com/o/sub/r",
		"git://github.com/o/r", "ssh://git@github.com:22/o/r", "https://user:hunter2@github.com/o/r",
	} {
		if _, err := parseRemote(remote); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s gives %v", remote, err)
		}
	}
}

func TestTurnsKeepOrder(t *testing.T) {
	var line turns
	end, err := line.take(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	waiting := func(want int) {
		for {
			line.mu.Lock()
			got := len(line.lines["a"])
			line.mu.Unlock()
			if got == want {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	var order []int
	var done sync.WaitGroup
	leaving, leave := context.WithCancel(context.Background())
	for i := range 5 {
		ctx := context.Background()
		if i == 2 {
			ctx = leaving
		}
		done.Go(func() {
			next, err := line.take(ctx, "a")
			if err != nil {
				return
			}
			order = append(order, i)
			next()
		})
		waiting(i + 2)
	}
	leave()
	waiting(5)
	if other, err := line.take(context.Background(), "b"); err != nil {
		t.Error(err)
	} else {
		other()
	}
	end()
	done.Wait()
	if len(order) != 4 || order[0] != 0 || order[1] != 1 || order[2] != 3 || order[3] != 4 {
		t.Errorf("the order is %v", order)
	}
	if len(line.lines) != 0 {
		t.Errorf("lines are left: %v", line.lines)
	}
}

func TestRetryAfter(t *testing.T) {
	for header, want := range map[string]time.Duration{
		"0": 0, "30": 30 * time.Second, "": time.Second, "soon": time.Second, "-4": time.Second,
	} {
		if got := retryAfter(header); got != want {
			t.Errorf("Retry-After %q waits %s", header, got)
		}
	}
}

func TestAppLinkCarriesTheShippedManifest(t *testing.T) {
	manifest, err := os.ReadFile(filepath.Join("..", manifestFileName))
	if err != nil {
		t.Fatal(err)
	}
	parse := func(text string) map[string]any {
		t.Helper()
		var parsed map[string]any
		if err := yaml.Unmarshal([]byte(text), &parsed); err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	for _, name := range []string{"Claude Code (mac)", "true", `a: "b" # 'c'`, strings.Repeat("é", 35)} {
		text, err := appLink(manifest, name)
		if err != nil {
			t.Fatal(err)
		}
		link, err := url.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		want := parse(string(manifest))
		want["display_information"].(map[string]any)["name"] = name
		want["features"].(map[string]any)["bot_user"].(map[string]any)["display_name"] = name
		got := parse(link.Query().Get("manifest_yaml"))
		if link.Host != "api.slack.com" || link.Query().Get("new_app") != "1" || !reflect.DeepEqual(got, want) {
			t.Errorf("the link for %q is %s", name, link)
		}
	}
	for name, says := range map[string]string{"": "empty", strings.Repeat("é", 36): "36 characters"} {
		if link, err := appLink(manifest, name); link != "" || err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("the name %q gives %q, %v", name, link, err)
		}
	}
}
