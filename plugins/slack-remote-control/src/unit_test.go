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
    relay: decisions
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
			"repo:github.com/TheVoskamps/Market", "T1", "C1", "decisions", "C1",
			channelRecord{"2026", "private external-shared", "2026-12-18T09:30:00Z"},
		},
		{"github.com", "TheVoskamps", "other"}: {"org:github.com/thevoskamps", "T1", "C2", "", "", channelRecord{}},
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
		if err != nil || parsed.idleTimeout != 5*time.Minute || len(parsed.routes) != 0 ||
			parsed.relay != relayDecisions || len(parsed.decisionPatterns) != 0 ||
			parsed.olderClients != (olderClients{minors: 2}) || parsed.threadPrefix != "" {
			t.Errorf("%q parses to %+v, %v", text, parsed, err)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if loaded, err := loadConfig(); err != nil || loaded.relay != relayDecisions || len(loaded.decisionPatterns) != 0 {
		t.Errorf("without a config.yml the config is %+v, %v", loaded, err)
	}
	if slackTimeout != 10*time.Second || hubWait != 15*time.Second || formTimeout != time.Hour {
		t.Error("a timeout has another default than specified")
	}
	if pingInterval != 30*time.Second || pingTimeout != 10*time.Second {
		t.Error("the pings have other times than specified")
	}
	if finalWait != 10*time.Second || deliveryWait != 10*time.Second {
		t.Error("a wait before a message has another length than specified")
	}
}

func TestHoldsDecision(t *testing.T) {
	const own = "decision-patterns:\n  - '^Choose:'\n  - 'now\\?$'\n"
	for _, test := range []struct {
		config, text string
		want         bool
	}{
		{"", "## Decision 3", false},
		{own, "Decision 3", false},
		{own, "a\nChoose: b", true},
		{own, "Ship it now?\r\n", true},
		{own, "Ship it now?\nor not", true},
		{own, "Choose\n:", false},
		{"decision-patterns: []", "Decision 3", false},
	} {
		parsed, err := parseConfig([]byte(test.config))
		if err != nil {
			t.Fatal(err)
		}
		if got := parsed.holdsDecision(test.text); got != test.want {
			t.Errorf("with %q the text %q holds a decision: %t", test.config, test.text, got)
		}
	}
}

func TestEndsOnQuestion(t *testing.T) {
	for text, want := range map[string]bool{
		"So:\nMerge it?":        true,
		"Merge it? \r\n \n\t\n": true,
		"**Merge it?**":         true,
		"_~~`Merge it?`~~_ ":    true,
		"(\"Merge [it?]\")":     true,
		"“Merge ‘it?’”":         true,
		"Merge it?\nI wait.":    false,
		"Merge it?\n**":         false,
		"Merge it? Yes.":        false,
		"Merge it?!":            false,
		"":                      false,
	} {
		if got := endsOnQuestion(text); got != want {
			t.Errorf("the text %q ends on a question: %t", text, got)
		}
	}
}

func TestOlderClients(t *testing.T) {
	for _, test := range []struct {
		value, hub, client string
		serves             bool
		oldest             string
	}{
		{"2", "1.5.3", "1.3.0", true, "1.3.0"},
		{"2", "1.5.3", "1.2.9", false, "1.3.0"},
		{"2", "1.5.3", "0.5.3", false, "1.3.0"},
		{"2", "1.1.0", "1.0.0", true, "1.0.0"},
		{"0", "1.5.3", "1.5.0", true, "1.5.0"},
		{"0", "1.5.3", "1.4.9", false, "1.5.0"},
		{"99999999999999999999", "1.5.3", "1.0.0", true, "1.0.0"},
		{sameMajor, "2.50.0", "2.0.1", true, "2.0.0"},
		{sameMajor, "2.50.0", "1.50.0", false, "2.0.0"},
	} {
		parsed, err := parseConfig([]byte("older-clients: " + test.value))
		if err != nil {
			t.Fatal(err)
		}
		if got := parsed.olderClients.serves(test.hub, test.client); got != test.serves {
			t.Errorf("with %s a hub %s serves %s: %t", test.value, test.hub, test.client, got)
		}
		if got := parsed.olderClients.oldest(test.hub); got != test.oldest {
			t.Errorf("with %s a hub %s serves from %s", test.value, test.hub, got)
		}
	}
}

func TestToMrkdwn(t *testing.T) {
	for markdown, want := range map[string]string{
		"# Top\n### **Bold** head ##":                    "*Top*\n*Bold head*",
		"a **bold** and **two words**":                   "a *bold* and *two words*",
		"**has `code**` in**":                            "*has `code**` in*",
		"[a & b](https://x.y/?a=1&b=2) <c>":              "<https://x.y/?a=1&amp;b=2|a &amp; b> &lt;c&gt;",
		"[`f`](https://x/a_(b)) [no] (x)":                "<https://x/a_(b)|`f`> [no] (x)",
		"- one\n* two\n  - three\n-no":                   "• one\n• two\n  • three\n-no",
		"`a < b && **c**` && d":                          "`a < b && **c**` &amp;&amp; d",
		"``x ` <y>`` <z>":                                "``x ` <y>`` &lt;z&gt;",
		"an ` open <tick":                                "an ` open &lt;tick",
		"```go\n# <a> **b**\n- c\n```\n# d":              "```go\n# <a> **b**\n- c\n```\n*d*",
		"~~~\n```\n<a>\n~~~\n<b>":                        "~~~\n```\n<a>\n~~~\n&lt;b&gt;",
		"- x\n\n      ```\n      <a>\n      ```":         "• x\n\n      ```\n      &lt;a&gt;\n      ```",
		"[**b** `**c**` ` **d**](https://x)":             "<https://x|b `**c**` ` d>",
		"- ```go\n  <a> **b**\n  ```\n- **c**":           "• ```go\n  <a> **b**\n  ```\n• *c*",
		"1. - ~~~\n- <a>\n- ~~~\n~~~\n<b>":               "1. • ~~~\n• &lt;a&gt;\n• ~~~\n~~~\n<b>",
		"- ```a` <b>":                                    "• ```a` &lt;b&gt;",
		"> ```go\n> <a> **b**\n>\n> > c\n> ```\n> **d**": "&gt; ```go\n&gt; <a> **b**\n&gt;\n&gt; > c\n&gt; ```\n&gt; *d*",
		"- > > ~~~\n  > > - <a>\n  > **b**":              "• &gt; &gt; ~~~\n  &gt; &gt; - <a>\n  &gt; *b*",
		"> - ```\n>   <a>\n**b**":                        "&gt; • ```\n&gt;   <a>\n*b*",
		"[a `b](https://x) <c>` & **d**":                 "[a `b](https://x) <c>` &amp; *d*",
		"[a `b](https://x`y) <c>":                        "[a `b](https://x`y) &lt;c&gt;",
		"[a ` b](https://x) `` <c>":                      "<https://x|a ` b> `` &lt;c&gt;",
		"2 * 3 * 4 ** 5":                                 "2 * 3 * 4 ** 5",
		"":                                               "",

		// A code span over several lines, and what ends its paragraph.
		"Run `echo a\n**b** <c> [d](https://e)` now **f**": "Run `echo a\n**b** <c> [d](https://e)` now *f*",
		"`a\r\n**b**` **c**\r\nd":                          "`a\r\n**b**` *c*\nd",
		"> `a\n> **b**` <c>":                               "&gt; `a\n&gt; **b**` &lt;c&gt;",
		"> `a\n**b**`":                                     "&gt; `a\n**b**`",
		"- `a\n  **b**`\n- `c\n\n**d**`":                   "• `a\n  **b**`\n• `c\n\n*d*`",
		"- `a\n      - **b**`":                             "• `a\n      - **b**`",
		"`a\n# b`\n**c**":                                  "`a\n*b`*\n*c*",
		"`a\n- **b**`":                                     "`a\n• *b*`",
		"`a\n2. **b**`":                                    "`a\n2. **b**`",
		"`a\n1. **b**`":                                    "`a\n1. *b*`",
		"`a\n---\n**b**`":                                  "*`a*\n*b*`",
		"`a\n***\n**b**`":                                  "`a\n***\n*b*`",
		"`a\n```\n**b**`\n```\n**c**":                      "`a\n```\n**b**`\n```\n*c*",
		"`a\n> **b**`":                                     "`a\n&gt; *b*`",
		"\\` **a** \\`":                                    "\\` *a* \\`",

		// Blocks in containers.
		"> - one\n> * two\n> ## Head\n> > # **In**":      "&gt; • one\n&gt; • two\n&gt; *Head*\n&gt; &gt; *In*",
		"- > # a\n- # b\n- - c\n1. - d\n2) * e":          "• &gt; *a*\n• *b*\n• • c\n1. • d\n2) • e",
		"- a\n  - b\n\n    # c\n\n    - d":               "• a\n  • b\n\n    *c*\n\n    • d",
		"-\t# a\n\t# b":                                  "•\t*a*\n\t*b*",
		"-\n* ":                                          "•\n• ",
		"> ~~~\n> <a>\n\n> <b>":                          "&gt; ~~~\n&gt; <a>\n\n&gt; &lt;b&gt;",
		"```\r\n<a>\r\n```\r\n<b>\r":                     "```\r\n<a>\r\n```\r\n&lt;b&gt;",
		"    ```\n**a**":                                 "    ```\n*a*",
		"Two **a**\nlines `b`\n===\nc <d>\n---":          "*Two a*\n*lines `b`*\n*c &lt;d&gt;*",
		"* * *\n- - -\n---":                              "* * *\n- - -\n---",
		"a ` | b\n---|---\nc ` | **d**\n\n` **e**":       "a ` | b\n---|---\nc ` | *d*\n\n` *e*",
		"| `a \\| b` | [c](https://x) |\n|:-:|-|\n**d**": "| `a \\| b` | <https://x|c> |\n|:-:|-|\n*d*",

		// A line of a code block that looks like its end, but is indented too far or
		// has more than spaces and tabs behind the fence.
		"1. Change it:\n\n   ```python\n   def f():\n       \"\"\"\n       ```\n       a < b && **c**\n       ```\n       \"\"\"\n   ```\n\nThen **done**.": "1. Change it:\n\n   ```python\n   def f():\n       \"\"\"\n       ```\n       a < b && **c**\n       ```\n       \"\"\"\n   ```\n\nThen *done*.",
		"- x\n\n     ```\n          ```\n      <a>\n     ```\n- **b**":                                                                                      "• x\n\n     ```\n          ```\n      <a>\n     ```\n• *b*",
		"  ```\n     ```\n<a>\n  ```\n**b**": "  ```\n     ```\n<a>\n  ```\n*b*",
		"```\n```\u00a0\n<a>\n```\n**b**":    "```\n```\u00a0\n<a>\n```\n*b*",

		// Fences for which what is around them decides whether they open a code block.
		"1. Open a block with:\n\n       ```\n\n   Then **do** it & see [docs](https://x.y) <now>.\n\n   - a bullet": "1. Open a block with:\n\n       ```\n\n   Then *do* it &amp; see <https://x.y|docs> &lt;now&gt;.\n\n   • a bullet",
		"-     ~~~\n- **a**":                           "•     ~~~\n• *a*",
		"-\n\n    ~~~\n**a**":                          "•\n\n    ~~~\n*a*",
		"a | b\n---|---\n    ~~~\n**c**":               "a | b\n---|---\n    ~~~\n*c*",
		"#\n    ~~~\n**a**":                            "#\n    ~~~\n*a*",
		"<pre>\n~~~\n\n- <a>\n</pre>\n- **b**":         "&lt;pre&gt;\n~~~\n\n- &lt;a&gt;\n&lt;/pre&gt;\n• *b*",
		"> <!-- a\n> ~~~\n> -->\n> - **b**":            "&gt; &lt;!-- a\n&gt; ~~~\n&gt; --&gt;\n&gt; • *b*",
		"<details>\n~~~\n\n~~~\n<a>\n~~~\n**b**":       "&lt;details&gt;\n~~~\n\n~~~\n<a>\n~~~\n*b*",
		"<x y='z'>\n~~~\n\n**a**\n<x>\n~~~\n<b>\n~~~":  "&lt;x y='z'&gt;\n~~~\n\n*a*\n&lt;x&gt;\n~~~\n<b>\n~~~",
		"- <div>\n~~~\n<a>\n~~~\n<!-- b -->\n~~~\n<c>": "• &lt;div&gt;\n~~~\n<a>\n~~~\n&lt;!-- b --&gt;\n~~~\n<c>",
		"a | b\n---|---\n2. ~~~\n   <c>":               "a | b\n---|---\n2. ~~~\n   <c>",
		"a\n01. ~~~\n    <c>":                          "a\n01. ~~~\n    <c>",

		// Bold texts and links over lines and in each other.
		"**a\n  b `c\nd` e**":                     "*a*\n  *b `c\nd` e*",
		"> **a\n> b**":                            "&gt; *a*\n&gt; *b*",
		"***a*** **b *c*** ***d** e*":             "_*a*_ *b _c_* _*d* e_",
		"**[a](https://x)** [**b** c](https://y)": "*<https://x|a>* <https://y|b c>",
		"**a [b** c](https://x)":                  "**a <https://x|b** c>",
		"\\**a** \\[b](https://x)":                "\\*_a_* \\[b](https://x)",
		"> [a\n> b](https://x 'c\n> d') **e**":    "&gt; <https://x|a b> *e*",
		"[a](<https://x/b c> \"d\") [e](https://x/(f(g))) [h](https://x (i))": "<https://x/b%20c|a> <https://x/(f(g))|e> <https://x|h>",
		"[a [b](https://x) c](https://y)":                                     "[a <https://x|b> c](https://y)",
		"[![a](https://x)](https://y) ![b](https://z)":                        "<https://y|a> !<https://z|b>",
		"[a `<b>`](https://x) [`c & d`](https://y)":                           "a `<b>` (<https://x>) <https://y|`c & d`>",
		"[](https://x) [a]()":                                                 "<https://x> [a]()",
	} {
		if got := toMrkdwn(markdown); got != want {
			t.Errorf("%q becomes %q; want %q", markdown, got, want)
		}
	}
}

func TestSplitMessage(t *testing.T) {
	line := strings.Repeat("é", 1000)
	if got := splitMessage(strings.Join([]string{line, line, line, line, "end"}, "\n")); len(got) != 2 ||
		got[0] != strings.Join([]string{line, line, line}, "\n") || got[1] != line+"\nend" {
		t.Errorf("the lines give %d messages", len(got))
	}
	long := strings.Repeat("x", 3500) + strings.Repeat("y", 3500) + "z"
	if got := splitMessage("a\n" + long + "\nb"); !reflect.DeepEqual(got, []string{"a", long[:3500], long[3500:7000], "z\nb"}) {
		t.Errorf("a long line gives %d messages", len(got))
	}
	if got := splitMessage(long[:3500]); len(got) != 1 {
		t.Errorf("3500 characters give %d messages", len(got))
	}
}

func TestPreviewCannotLeaveItsBlock(t *testing.T) {
	blocks := promptBlocks(permissionRequest{ID: "abcde", Tool: "Bash", Preview: "```<!channel>" + strings.Repeat("é", 3000)}, "Bash")
	text := blocks[1]["text"].(block)["text"].(string)
	inner := strings.TrimSuffix(strings.TrimPrefix(text, "```\n"), "\n```")
	if length := len([]rune(inner)); length != 2500 || strings.ContainsAny(inner, "`<>") {
		t.Errorf("the preview has %d characters: %.40s", length, inner)
	}
}

func TestSessionStateFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	want := sessionState{
		SchemaVersion: 1, Workspace: "T1", Channel: "C1", ThreadTS: "1700000000.000100", Name: "a: \"b\"", LastReplyTS: "1700000000.000200",
		Relay: relayDecisions, Paused: true, Ended: endedClean,
	}
	if err := saveSessionState("s-1", want); err != nil {
		t.Fatal(err)
	}
	if got, err := loadSessionState("s-1"); err != nil || got != want {
		t.Errorf("the state is %v, %v", got, err)
	}
	path, _ := sessionPath("s-1")
	before, _ := os.Stat(path)
	dir, _ := os.Stat(filepath.Dir(path))
	if before.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 {
		t.Errorf("the modes are %s and %s", before.Mode(), dir.Mode())
	}
	if err := saveSessionState("s-1", want); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(path); os.SameFile(before, after) {
		t.Error("the file was written in place, not replaced")
	}
	data, _ := os.ReadFile(path)
	for _, malformed := range []string{
		"", "[", strings.Replace(string(data), "schema-version: 1", "schema-version: 2", 1),
		strings.Replace(string(data), "schema-version: 1", "schema-version: 1.5", 1),
		strings.Replace(string(data), "schema-version: 1", "schema-version: 1.0", 1),
		"schema-version: 1\nworkspace: T1\nchannel: C1\n",
		strings.Replace(string(data), "thread-ts", "thread", 1), strings.Replace(string(data), relayDecisions, "some", 1),
	} {
		if err := os.WriteFile(path, []byte(malformed), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadSessionState("s-1"); !startsAnew(err) {
			t.Errorf("%q gives %v", malformed, err)
		}
	}
	for _, id := range []string{"", "..", "a/b"} {
		if err := saveSessionState(id, want); err == nil {
			t.Errorf("the session ID %q is taken", id)
		}
	}
}

func TestBackoff(t *testing.T) {
	var retry backoff
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60, 60} {
		if got := retry.next(&slackRefusal{"auth.test", "fatal_error"}); got != want*time.Second {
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

func TestBeforeTS(t *testing.T) {
	for ts, want := range map[string]string{
		"1700000000.000100": "1700000000.000099", "1700000000.000000": "1699999999.999999", "10.000001": "10.000000",
	} {
		if got := beforeTS(ts); got != want {
			t.Errorf("before %s is %s; want %s", ts, got, want)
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
		"routes: []":                             "routes",
		"older-clients: -1":                      "older-clients",
		"older-clients: 1.5":                     "older-clients",
		"older-clients: all":                     "older-clients",
		"older-clients:":                         "older-clients",
		"older-clients: 99999999999999999999abc": "older-clients",
		"relay: some":                            "relay",
		"thread-prefix: []":                      "thread-prefix",
		"decision-patterns: x":                   "decision-patterns",
		"decision-patterns: ['a', '(b']":         "(b",
		entry + "    workspace: T1\n    channel: C1\n    relay: some":            "relay",
		entry + "    workspace: T1\n    channel: C1\n    thread-prefix: x":       "thread-prefix",
		entry + "    workspace: T1\n    channel: C1\n    decision-patterns: [x]": "decision-patterns",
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
