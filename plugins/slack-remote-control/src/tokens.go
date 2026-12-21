package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// formTimedOutStatus is the exit status of `tokens` when nobody saved a
	// pair in time. The slack-connect skill names the same number.
	formTimedOutStatus = 3
	maxFormBytes       = 64 << 10
)

var formPage = template.Must(template.New("form").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<title>Slack tokens</title>
<style>
body { font: 16px/1.5 system-ui, sans-serif; max-width: 34rem; margin: 3rem auto; padding: 0 1rem; }
label { display: block; margin: 1rem 0; }
input { display: block; width: 100%; box-sizing: border-box; font: inherit; padding: .4rem; }
.problem { color: #b00020; }
</style>
<h1>Slack tokens</h1>
{{if .Stored}}<p>The tokens for {{.Stored}} are stored. You can close this page.</p>
{{else}}{{range .Problems}}<p class="problem">{{.}}</p>
{{end}}<form method="post" autocomplete="off">
<label>Bot token (starts with xoxb-)
<input type="password" name="bot-token" required autocomplete="off"></label>
<label>App-level token (starts with xapp-)
<input type="password" name="app-token" required autocomplete="off"></label>
<button type="submit">Save</button>
</form>
{{end}}</html>
`))

type formView struct {
	Stored   string
	Problems []string
}

// tokenForm is the page that collects one workspace's tokens.
type tokenForm struct {
	path  string
	dir   string
	slack *slackClient
	done  chan struct{} // closed once a pair is stored

	mu         sync.Mutex // held while a Save runs
	team       slackTeam  // set once a pair is stored
	restartErr error
}

// runTokens is the `tokens` command.
func runTokens(args []string, stdout io.Writer) error {
	if _, err := parseArgs(newFlagSet("tokens"), args, 0); err != nil {
		return err
	}
	dir, err := stateDir()
	if err != nil {
		return err
	}
	secret := make([]byte, 16)
	_, _ = rand.Read(secret) // It never returns an error.
	form := &tokenForm{path: "/" + hex.EncodeToString(secret), dir: dir, slack: newSlackClient(), done: make(chan struct{})}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("serving the form: %w", err)
	}
	server := &http.Server{Handler: form, ReadHeaderTimeout: bodyTimeout, DisableGeneralOptionsHandler: true}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	if _, err := fmt.Fprintf(stdout, "form http://%s%s\n", listener.Addr(), form.path); err != nil {
		return err
	}

	select {
	case <-form.done:
	case err := <-failed:
		return fmt.Errorf("serving the form: %w", err)
	case <-time.After(formTimeout):
	}
	// Shutdown lets a Save that is under way finish and its page go out.
	ctx, cancel := context.WithTimeout(context.Background(), 2*slackTimeout+hubWait+flushTimeout)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		_ = server.Close()
	}
	return form.report(stdout)
}

// report prints the stored workspace, or says that none was stored.
func (f *tokenForm) report(stdout io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.team.ID == "" {
		return &commandFailure{formTimedOutStatus, fmt.Sprintf("no tokens were saved within %s", formTimeout)}
	}
	if _, err := fmt.Fprintf(stdout, "workspace %s %s\n", f.team.ID, f.team.Name); err != nil {
		return err
	}
	if f.restartErr != nil {
		return fmt.Errorf("the tokens are stored, but the running hub still has the old ones: %w", f.restartErr)
	}
	return nil
}

func (f *tokenForm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != f.path {
		http.NotFound(w, r)
		return
	}
	var view formView
	switch r.Method {
	case http.MethodGet, http.MethodHead:
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
		view = f.save(r)
	default:
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("Cache-Control", "no-store")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	// A failed write means that the browser is gone.
	_ = formPage.Execute(w, view)
}

// save checks the submitted pair with Slack and stores it when both tokens
// pass. The view it returns shows the outcome and never a token.
func (f *tokenForm) save(r *http.Request) formView {
	if err := r.ParseForm(); err != nil {
		return formView{Problems: []string{"The form could not be read. Try again."}}
	}
	pair := tokenPair{
		App: strings.TrimSpace(r.PostForm.Get("app-token")),
		Bot: strings.TrimSpace(r.PostForm.Get("bot-token")),
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.team.ID != "" {
		return formView{Stored: f.team.label()}
	}

	// The Save finishes even when the browser closes the page.
	ctx := context.WithoutCancel(r.Context())
	var problems []string
	team, err := f.slack.authTest(ctx, pair.Bot)
	if err == nil && team.ID == "" {
		err = errors.New("auth.test named no workspace for it")
	}
	if err != nil {
		problems = append(problems, "The bot token failed: "+err.Error())
	}
	if _, err := f.slack.connectionsOpen(ctx, pair.App); err != nil {
		problems = append(problems, "The app-level token failed: "+err.Error())
	}
	if len(problems) == 0 {
		if err := storeTokens(f.dir, team.ID, pair); err != nil {
			problems = append(problems, "Both tokens passed, but storing them failed: "+err.Error())
		}
	}
	if len(problems) > 0 {
		return formView{Problems: problems}
	}
	f.team = team
	f.restartErr = newHubClient(f.dir).restart()
	close(f.done)
	return formView{Stored: team.label()}
}

func (t slackTeam) label() string {
	return fmt.Sprintf("%s (%s)", t.Name, t.ID)
}
