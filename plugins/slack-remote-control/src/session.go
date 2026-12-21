package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

const (
	mcpRevision = "2025-11-25"
	approveTool = "approve_channel"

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

	mu      sync.Mutex
	asked   int
	waiting map[string]chan rpcMessage // by the ID of the request to the client
}

// runSession is the `session` command. It serves until stdin ends.
func runSession(args []string, stdin io.Reader, stdout io.Writer) error {
	if _, err := parseArgs(newFlagSet(sessionSubcommand), args, 0); err != nil {
		return err
	}
	server := &sessionServer{out: stdout, waiting: map[string]chan rpcMessage{}}
	lines := bufio.NewReader(stdin)
	for {
		line, err := lines.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 || err == nil {
			server.receive(line)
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
	case message.Method != "": // A notification, none of which the server needs.
	case message.Result != nil || message.Error != nil:
		s.settle(message)
	default:
		s.refuse(nil, rpcInvalidRequest, "the message has no method, result or error")
	}
}

func (s *sessionServer) answer(request rpcMessage) {
	switch request.Method {
	case "initialize":
		s.reply(request.ID, map[string]any{
			"protocolVersion": mcpRevision,
			"capabilities":    map[string]any{"tools": struct{}{}},
			"serverInfo":      map[string]string{"name": programName, "version": version},
		})
	case "ping":
		s.reply(request.ID, struct{}{})
	case "tools/list":
		s.reply(request.ID, map[string]any{"tools": []any{map[string]any{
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
		}}})
	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(request.Params, &call); err != nil {
			s.refuse(request.ID, rpcInvalidParams, "the parameters name no tool")
			return
		}
		if call.Name != approveTool {
			s.refuse(request.ID, rpcInvalidParams, fmt.Sprintf("there is no tool %q", call.Name))
			return
		}
		go func() {
			text, err := s.approveChannel(call.Arguments)
			if err != nil {
				text = programName + ": " + oneLine(err.Error())
			}
			s.reply(request.ID, toolResult{Content: []toolContent{{"text", text}}, IsError: err != nil})
		}()
	default:
		s.refuse(request.ID, rpcMethodNotFound, "method not found")
	}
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
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	hub := newHubClient(dir)
	shown, err := hub.channel(of)
	if err != nil {
		return "", err
	}
	if of.isApproved() && of.record.matches(shown) {
		return fmt.Sprintf("already approved: `%s`, %s", shown.Name, spokenVisibility(shown.Visibility)), nil
	}
	yes, err := s.ask(approvalQuestion(of, shown))
	if err != nil {
		return "", err
	}
	if !yes {
		return "not approved", nil
	}
	// Only the time comes from after the yes. The name and visibility stay those
	// the person saw, so the hub stops a channel that changed during the dialog.
	now, err := hub.channel(of)
	if err == nil {
		err = saveApproval(of, channelRecord{Name: shown.Name, Visibility: shown.Visibility, At: now.At})
	}
	if err != nil {
		return "", fmt.Errorf("the approval was not saved: %w", err)
	}
	return fmt.Sprintf("approved: `%s`, %s, for %s", shown.Name, spokenVisibility(shown.Visibility), of.key), nil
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
	} else if dir := os.Getenv(projectDirEnv); filepath.IsAbs(dir) {
		repo, err = originRepository(dir)
	} else {
		err = fmt.Errorf("finding the repository without `repo` needs %s, which is %q and not an absolute path", projectDirEnv, dir)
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
