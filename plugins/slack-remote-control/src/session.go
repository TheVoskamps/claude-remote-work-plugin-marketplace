package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	mcpRevision = "2025-11-25"
	approveTool = "approve_channel"
	syncTool    = "sync"      // called by a hook when a turn starts
	postTool    = "post"      // called by a hook when a turn ends
	relayTool   = "set_relay" // called by Claude

	// Claude Code takes messages for a session, and verdicts on a tool use, from
	// a server that declares these capabilities.
	channelCapability    = "claude/channel"
	permissionCapability = "claude/channel/permission"

	channelMethod           = "notifications/claude/channel"
	permissionMethod        = "notifications/claude/channel/permission"
	permissionRequestMethod = "notifications/claude/channel/permission_request"

	instructions = `Messages from Slack arrive as <channel source="` + channelSource + `" ...>. ` +
		"A person wrote each of them in this session's Slack thread. What you end a turn with is posted there by itself, so answer as usual."

	notEnabled = programName + ": not enabled for this session"
)

// signalGrace is how long the end of stdin waits for a signal that was sent just
// before it.
const signalGrace = 50 * time.Millisecond

const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
)

// rpcMessage is a JSON-RPC message as it arrives.
type rpcMessage struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcRequest struct {
	Version string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcNotification struct {
	Version string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcAnswer struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // null when nil
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// sessionServer is the MCP server of one Claude Code session. It asks the
// person at the terminal, and reaches Slack only through the hub.
type sessionServer struct {
	writing sync.Mutex // held while a message is written
	out     io.Writer

	// enabled says that the session runs in Slack. Without it approve_channel is
	// the only tool that does more than answer.
	enabled bool
	jobs    *jobs         // all that uses talk while they run
	talk    *conversation // the session's thread
	syncs   atomic.Int64  // the sync calls that were given to jobs

	mu      sync.Mutex
	client  *hubClient // set by the first use of the hub
	asked   int
	waiting map[string]chan rpcMessage // by the ID of the request to the client
}

// runSession is the `session` command. It serves until stdin ends, or until
// SIGINT or SIGTERM, with which Claude Code ends a session. After a signal it also
// ends the conversation, which the end of stdin alone does not, and returns nil: a
// failure then shows only on stderr.
func runSession(args []string, stdin io.Reader, stdout io.Writer) error {
	if _, err := parseArgs(newFlagSet(sessionSubcommand), args, 0); err != nil {
		return err
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)

	server := &sessionServer{
		out: stdout, enabled: os.Getenv(enabledEnv) == enabledValue, jobs: newJobs(), waiting: map[string]chan rpcMessage{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server.talk = newConversation(ctx, server)
	go server.jobs.run(ctx)

	ended := make(chan error, 1)
	go func() { ended <- server.serve(stdin) }()
	select {
	case <-signals:
	case err := <-ended:
		select {
		case <-signals:
			if err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "%s: %s\n", programName, oneLine(err.Error()))
			}
		case <-time.After(signalGrace):
			return err
		}
	}
	// Once the jobs have stopped, nothing else uses the conversation.
	cancel()
	<-server.jobs.stopped
	if err := server.talk.end(context.Background()); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%s: ending the session: %s\n", programName, oneLine(err.Error()))
	}
	return nil
}

// serve handles the lines of stdin until it ends.
func (s *sessionServer) serve(stdin io.Reader) error {
	lines := bufio.NewReader(stdin)
	for {
		line, err := lines.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 || err == nil {
			s.receive(line)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading stdin: %w", err)
		}
	}
}

// receive handles one line. It never waits for a dialog, whose answer is a
// later line.
func (s *sessionServer) receive(line []byte) {
	if !json.Valid(line) {
		s.refuse(nil, rpcParseError, "the message is not JSON")
		return
	}
	var message rpcMessage
	err := json.Unmarshal(line, &message)
	usableID := len(message.ID) > 0 && (message.ID[0] == '"' || message.ID[0] == '-' || message.ID[0] >= '0' && message.ID[0] <= '9')
	if !usableID && message.ID != nil && message.Method != "" || err != nil || message.Version != "2.0" {
		if !usableID {
			message.ID = nil
		}
		s.refuse(message.ID, rpcInvalidRequest, "the message is not a JSON-RPC 2.0 message")
		return
	}
	switch {
	case message.Method != "" && usableID:
		s.answer(message)
	case message.Method == permissionRequestMethod:
		s.receivePermissionRequest(message.Params)
	case message.Method != "": // A notification that the server does not need.
	case message.Result != nil || message.Error != nil:
		s.settle(message)
	default:
		s.refuse(nil, rpcInvalidRequest, "the message has no method, result or error")
	}
}

// tools is the answer to tools/list.
var tools = []map[string]any{
	{
		"name": approveTool,
		"description": "Ask the person at the terminal, in a dialog, whether a repository may use the Slack channel of its route, " +
			"and save a yes in config.yml. Use it when a slack-remote-control command says to open the approval dialog.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{repoFlag: map[string]string{
				"type":        "string",
				"description": "The repository, as <host>/<owner>/<repo>. Without it, the one this session started in.",
			}},
			"additionalProperties": false,
		},
	},
	{
		"name":        syncTool,
		"description": "Called by the plugin's hook when a turn starts. Never call it yourself.",
		"inputSchema": hookSchema("session_id", "cwd", "session_title"),
	},
	{
		"name":        postTool,
		"description": "Called by the plugin's hook when a turn ends. Never call it yourself.",
		"inputSchema": hookSchema("session_id", "cwd", "text", "background_tasks"),
	},
	{
		"name": relayTool,
		"description": "Set which turns of this session are posted in its Slack thread. Use it when the person asks for all turns, " +
			"or only those that ask them something or answer their reply in the thread.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{"level": map[string]any{
				"type": "string",
				"enum": []string{relayTurns, relayDecisions},
				"description": relayTurns + " posts every turn, and " + relayDecisions + " only the turns that ask the person something " +
					"or answer their reply in the thread.",
			}},
			"required": []string{"level"},
		},
	},
}

func hookSchema(names ...string) map[string]any {
	properties := map[string]any{}
	for _, name := range names {
		properties[name] = map[string]string{"type": "string"}
	}
	return map[string]any{"type": "object", "properties": properties}
}

func (s *sessionServer) answer(request rpcMessage) {
	switch request.Method {
	case "initialize":
		s.reply(request.ID, map[string]any{
			"protocolVersion": mcpRevision,
			"capabilities": map[string]any{
				"tools":        struct{}{},
				"experimental": map[string]any{channelCapability: struct{}{}, permissionCapability: struct{}{}},
			},
			"serverInfo":   map[string]string{"name": programName, "version": version},
			"instructions": instructions,
		})
	case "ping":
		s.reply(request.ID, struct{}{})
	case "tools/list":
		s.reply(request.ID, map[string]any{"tools": tools})
	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(request.Params, &call); err != nil {
			s.refuse(request.ID, rpcInvalidParams, "the parameters name no tool")
			return
		}
		switch call.Name {
		case approveTool:
			go func() {
				text, err := s.approveChannel(call.Arguments)
				s.replyTool(request.ID, text, err)
			}()
		case syncTool, postTool:
			s.answerHook(request.ID, call.Name, call.Arguments)
		case relayTool:
			s.setRelay(request.ID, call.Arguments)
		default:
			s.refuse(request.ID, rpcInvalidParams, fmt.Sprintf("there is no tool %q", call.Name))
		}
	default:
		s.refuse(request.ID, rpcMethodNotFound, "method not found")
	}
}

// replyTool answers a call by Claude with the tool's text, or with its failure.
func (s *sessionServer) replyTool(id json.RawMessage, text string, err error) {
	if err != nil {
		text = personLine(err.Error())
	}
	s.reply(id, toolResult{Content: []toolContent{{"text", text}}, IsError: err != nil})
}

// personLine is one line that a person or Claude reads.
func personLine(text string) string { return programName + ": " + oneLine(text) }

// hookCall is the arguments of sync and post.
type hookCall struct {
	SessionID       string `json:"session_id"`
	CWD             string `json:"cwd"`
	SessionTitle    string `json:"session_title"`
	Text            string `json:"text"`
	BackgroundTasks string `json:"background_tasks"` // a JSON array, or a text that names no work
}

// answerHook answers a call by one of the plugin's hooks. Claude Code reads the
// answer as the hook's output, and may hide one that is marked as an error.
func (s *sessionServer) answerHook(id json.RawMessage, tool string, arguments json.RawMessage) {
	respond := func(lines []string) {
		output := struct {
			SystemMessage string `json:"systemMessage,omitempty"`
		}{strings.Join(lines, "\n")}
		text, _ := json.Marshal(output) // A string always encodes.
		s.reply(id, toolResult{Content: []toolContent{{"text", string(text)}}})
	}
	if !s.enabled {
		respond(nil)
		return
	}
	var call hookCall
	if err := json.Unmarshal(arguments, &call); err != nil {
		respond([]string{personLine(fmt.Sprintf("the arguments of %s are wrong: %v", tool, err))})
		return
	}
	if tool == syncTool {
		s.syncs.Add(1)
		s.jobs.add(func() { respond(s.talk.sync(call)) })
		return
	}
	s.jobs.add(func() {
		lines := s.talk.post(call)
		respond(lines)
		s.talk.deliverHeld()
	})
}

func (s *sessionServer) setRelay(id, arguments json.RawMessage) {
	if !s.enabled {
		s.replyTool(id, notEnabled, nil)
		return
	}
	var call struct {
		Level json.RawMessage `json:"level"`
	}
	if err := json.Unmarshal(arguments, &call); err != nil {
		s.replyTool(id, "", fmt.Errorf("the arguments of %s are wrong: %w", relayTool, err))
		return
	}
	var level string
	if err := json.Unmarshal(call.Level, &level); err != nil || level == "" {
		level = string(call.Level) // The error names a value that is no string as JSON.
	}
	if !isRelayLevel(level) {
		s.replyTool(id, "", errRelayLevel(level))
		return
	}
	s.jobs.add(func() {
		err := s.talk.setRelay(level)
		s.replyTool(id, fmt.Sprintf("The relay level of this session is now %s.", level), err)
	})
}

func (s *sessionServer) receivePermissionRequest(params json.RawMessage) {
	if !s.enabled {
		return
	}
	var asked permissionRequest
	if err := json.Unmarshal(params, &asked); err != nil || asked.ID == "" {
		_, _ = fmt.Fprintf(os.Stderr, "%s: a permission request has no usable parameters\n", programName)
		return
	}
	s.jobs.add(func() { s.talk.askPermission(asked) })
}

func (s *sessionServer) notify(method string, params any) {
	s.write(rpcNotification{Version: "2.0", Method: method, Params: params})
}

// hub returns the server's client of the hub, which is the same one on every call.
func (s *sessionServer) hub() (*hubClient, error) {
	dir, err := stateDir()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		s.client = newHubClient(dir)
	}
	return s.client, nil
}

func (s *sessionServer) reply(id json.RawMessage, result any) {
	s.write(rpcAnswer{Version: "2.0", ID: id, Result: result})
}

func (s *sessionServer) refuse(id json.RawMessage, code int, message string) {
	s.write(rpcAnswer{Version: "2.0", ID: id, Error: &rpcError{code, message}})
}

func (s *sessionServer) write(message any) {
	line, err := json.Marshal(message)
	if err == nil {
		s.writing.Lock()
		defer s.writing.Unlock()
		_, err = s.out.Write(append(line, '\n'))
	}
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%s: writing a message: %v\n", programName, err)
	}
}

// settle hands a response to the request it is for, and ignores one that is for
// none.
func (s *sessionServer) settle(response rpcMessage) {
	var id string
	if err := json.Unmarshal(response.ID, &id); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if waiting, exists := s.waiting[id]; exists {
		delete(s.waiting, id)
		waiting <- response
	}
}

// ask shows the person a question in a dialog and reports whether the answer is
// yes.
func (s *sessionServer) ask(question string) (bool, error) {
	answered := make(chan rpcMessage, 1)
	s.mu.Lock()
	s.asked++
	id := "question-" + strconv.Itoa(s.asked)
	s.waiting[id] = answered
	s.mu.Unlock()

	s.write(rpcRequest{Version: "2.0", ID: id, Method: "elicitation/create", Params: map[string]any{
		"mode":            "form",
		"message":         question,
		"requestedSchema": map[string]any{"type": "object", "properties": struct{}{}},
	}})
	response := <-answered
	if response.Error != nil {
		return false, fmt.Errorf("the dialog could not be shown: %s", response.Error.Message)
	}
	var result struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return false, fmt.Errorf("the dialog gave no usable answer: %w", err)
	}
	switch result.Action {
	case "accept":
		return true, nil
	case "decline", "cancel":
		return false, nil
	}
	return false, fmt.Errorf("the dialog gave the unknown answer %q", result.Action)
}

// approveChannel is the approve_channel tool. It writes an approval only after
// the person at the terminal said yes to what the approval records.
func (s *sessionServer) approveChannel(arguments json.RawMessage) (string, error) {
	of, err := sessionRoute(arguments)
	if err != nil {
		return "", err
	}
	answer, shown, err := s.approve(of)
	if err != nil {
		return "", err
	}
	if answer == notApproved {
		return "not approved", nil
	}
	if s.enabled {
		// The answer waits for the session to act on the approval.
		done := make(chan struct{})
		s.jobs.add(func() {
			s.talk.approved(of)
			close(done)
		})
		select {
		case <-done:
		case <-s.jobs.stopped:
		}
	}
	is := spokenVisibility(shown.Visibility)
	if answer == alreadyApproved {
		return fmt.Sprintf("already approved: `%s`, %s", shown.Name, is), nil
	}
	return fmt.Sprintf("approved: `%s`, %s, for %s", shown.Name, is, of.key), nil
}

// approval is what came of asking for one.
type approval int

const (
	notApproved     approval = iota // the person said no, or an error came with it
	newlyApproved                   // the person said yes, and config.yml says so
	alreadyApproved                 // nothing was asked
)

// approve asks the person to approve a route's channel as it is now, unless it
// is what they approved before. Without an error, it also returns the channel as
// it was before any dialog.
func (s *sessionServer) approve(of route) (approval, channelRecord, error) {
	hub, err := s.hub()
	if err != nil {
		return notApproved, channelRecord{}, err
	}
	shown, err := hub.channel(of)
	if err != nil {
		return notApproved, channelRecord{}, err
	}
	if of.isApproved() && of.record.matches(shown) {
		return alreadyApproved, shown, nil
	}
	yes, err := s.ask(approvalQuestion(of, shown))
	if err != nil || !yes {
		return notApproved, shown, err
	}
	// Only the time comes from after the yes. The name and visibility stay those
	// the person saw, so the hub stops a channel that changed during the dialog.
	now, err := hub.channel(of)
	if err == nil {
		err = saveApproval(of, channelRecord{Name: shown.Name, Visibility: shown.Visibility, At: now.At})
	}
	if err != nil {
		return notApproved, shown, fmt.Errorf("the approval was not saved: %w", err)
	}
	return newlyApproved, shown, nil
}

// projectRepository returns the repository of the directory that the session
// started in.
func projectRepository() (repository, error) {
	dir := os.Getenv(projectDirEnv)
	if !filepath.IsAbs(dir) {
		return repository{}, fmt.Errorf("finding the repository without `repo` needs %s, which is %q and not an absolute path", projectDirEnv, dir)
	}
	return originRepository(dir)
}

// sessionRoute returns the route of the repository that the tool's arguments
// name, or without one of the directory the session started in.
func sessionRoute(arguments json.RawMessage) (route, error) {
	var given struct {
		Repo *string `json:"repo"`
	}
	if arguments != nil {
		decoder := json.NewDecoder(bytes.NewReader(arguments))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&given); err != nil {
			return route{}, fmt.Errorf("the arguments of %s are wrong: %w", approveTool, err)
		}
	}
	var repo repository
	var err error
	if given.Repo != nil {
		repo, err = parseRepoArgument(*given.Repo)
	} else {
		repo, err = projectRepository()
	}
	if err != nil {
		return route{}, err
	}
	loaded, err := loadConfig()
	if err != nil {
		return route{}, err
	}
	return loaded.routeFor(repo)
}
