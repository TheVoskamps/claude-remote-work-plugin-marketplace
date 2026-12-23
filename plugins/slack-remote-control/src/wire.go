package main

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// hubRequest is the body of a request to the hub.
type hubRequest struct {
	Op        string          `json:"op"`
	Workspace string          `json:"workspace,omitempty"`
	Channel   string          `json:"channel,omitempty"`
	Approved  *channelRecord  `json:"approved,omitempty"` // the route's record of the channel
	Text      string          `json:"text,omitempty"`
	Blocks    json.RawMessage `json:"blocks,omitempty"`
	ThreadTS  string          `json:"thread_ts,omitempty"`
	TS        string          `json:"ts,omitempty"`    // the message to update
	After     string          `json:"after,omitempty"` // the newest reply a subscriber has seen
	Final     *finalReply     `json:"final,omitempty"`
}

// finalReply is what a subscriber asks the hub to post in its thread after it
// disconnects. hub.unregister states when the hub does not post it.
type finalReply struct {
	Text string `json:"text"`
}

const (
	codeBadRequest       = "bad-request"
	codeUnknownOp        = "unknown-op"
	codeNoTokens         = "no-tokens"
	codeTokensRefused    = "tokens-refused"
	codeProtocolMismatch = "protocol-mismatch"
	codeSlackError       = "slack-error"
	codeSlackUnreachable = "slack-unreachable"
	// codeChannelChanged means that the channel's name or visibility is not what
	// the request's approved record says.
	codeChannelChanged = "channel-changed"
	// codeSendAgain promises that the hub did not carry out the request: a post
	// did not reach Slack, and a subscribe opened no stream. A client sends the
	// request again on it, and on codeProtocolMismatch from a hub of a lower
	// version. On other codes only a session repeats a subscribe.
	codeSendAgain = "send-again"
)

var codeStatus = map[string]int{
	codeBadRequest:       http.StatusBadRequest,
	codeUnknownOp:        http.StatusBadRequest,
	codeNoTokens:         http.StatusConflict,
	codeTokensRefused:    http.StatusConflict,
	codeProtocolMismatch: http.StatusUpgradeRequired,
	codeSlackError:       http.StatusBadGateway,
	codeSlackUnreachable: http.StatusBadGateway,
	codeChannelChanged:   http.StatusConflict,
	codeSendAgain:        http.StatusServiceUnavailable,
}

// wireError is a failure as the hub answers it.
type wireError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *wireError) Error() string { return e.Message }

type errorBody struct {
	Error *wireError `json:"error"`
}

// writeJSON answers with a JSON body. It leaves a failed write to the server,
// which closes the connection.
func writeJSON(w http.ResponseWriter, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
