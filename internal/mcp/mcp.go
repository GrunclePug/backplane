// Package mcp offers the API of a running Backplane as tools over the Model Context Protocol:
// JSON-RPC messages, one per line, on standard input and output.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

// version is the protocol since it has no handshake: every request says what it speaks. Clients from
// before it start with initialize, and get one of the versions in handshakeVersions, newest first.
const version = "2026-07-28"

var handshakeVersions = []string{"2025-11-25", "2025-06-18"}

const (
	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServer       = "io.modelcontextprotocol/serverInfo"

	codeParse              = -32700
	codeInvalidRequest     = -32600
	codeUnknownMethod      = -32601
	codeInvalidParams      = -32602
	codeUnsupportedVersion = -32022

	maxMessage   = 1 << 20
	toolsTTL     = int(time.Hour / time.Millisecond) // in ms; the tools only change with the program
	finishWithin = 2 * time.Second                   // for calls that run when the input ends
)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type params struct {
	Meta            map[string]json.RawMessage `json:"_meta"`
	ProtocolVersion string                     `json:"protocolVersion"` // initialize
	Name            string                     `json:"name"`            // tools/call
	Arguments       json.RawMessage            `json:"arguments"`       // tools/call
	RequestID       json.RawMessage            `json:"requestId"`       // notifications/cancelled
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type server struct {
	api              *Client
	info             map[string]string
	jobWait, jobPoll time.Duration // the poll slows down from jobPoll to every 2 s
	handshake        bool          // the client sent initialize; only the reading goroutine touches it

	calls sync.WaitGroup

	mu      sync.Mutex // guards the rest
	out     io.Writer
	outErr  error
	running map[string]*context.CancelFunc // by request id
}

// Serve answers the messages on in until it ends.
func Serve(ctx context.Context, in io.Reader, out io.Writer, api *Client, programVersion string) error {
	return newServer(out, api, programVersion).serve(ctx, in)
}

func newServer(out io.Writer, api *Client, programVersion string) *server {
	return &server{
		api: api, out: out, info: map[string]string{"name": "backplane", "version": programVersion},
		jobWait: 2 * time.Minute, jobPoll: 250 * time.Millisecond,
		running: map[string]*context.CancelFunc{},
	}
}

func (s *server) serve(ctx context.Context, in io.Reader) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := bufio.NewReaderSize(in, 64<<10)
	var end error
	for end == nil && s.writeError() == nil { // without anyone to read the answers, there is no point
		line, err := readLine(lines)
		if errors.Is(err, errTooLong) {
			s.reply(nil, nil, &rpcError{Code: codeParse, Message: "a message can't be longer than 1 MiB"})
			continue
		}
		if line = bytes.TrimSpace(line); len(line) > 0 {
			s.handle(ctx, line)
		}
		end = err
	}
	// A client that has asked and closed its end still gets quick answers.
	timer := time.AfterFunc(finishWithin, cancel)
	defer timer.Stop()
	s.calls.Wait()
	if end != nil && end != io.EOF {
		return fmt.Errorf("read message: %w", end)
	}
	return s.writeError()
}

var errTooLong = errors.New("line too long")

// readLine returns the next line. One that is longer than maxMessage is skipped with errTooLong.
func readLine(in *bufio.Reader) ([]byte, error) {
	var line []byte
	size := 0
	for {
		part, err := in.ReadSlice('\n')
		if size += len(part); size <= maxMessage {
			line = append(line, part...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
		case size > maxMessage:
			return nil, errTooLong
		default:
			return line, err
		}
	}
}

func (s *server) handle(ctx context.Context, line []byte) {
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		if json.Valid(line) {
			id := m.ID // it is read even if another field has the wrong type
			if !isID(id) {
				id = nil
			}
			s.reply(id, nil, &rpcError{Code: codeInvalidRequest, Message: "a message is one JSON-RPC object"})
		} else {
			s.reply(nil, nil, &rpcError{Code: codeParse, Message: "this isn't JSON"})
		}
		return
	}
	var p params
	var paramsErr error
	if len(m.Params) > 0 {
		paramsErr = json.Unmarshal(m.Params, &p)
	}
	if len(m.ID) == 0 { // a notification gets no answer
		if m.Method == "notifications/cancelled" && paramsErr == nil {
			s.cancel(p.RequestID)
		}
		return
	}
	id := m.ID
	if m.JSONRPC != "2.0" || m.Method == "" || !isID(id) {
		if m.Method == "" || !isID(id) { // without a method, the id may be of something else
			id = nil
		}
		s.reply(id, nil, &rpcError{Code: codeInvalidRequest, Message: "a request has jsonrpc 2.0, a method, and a string or number as its id"})
		return
	}
	if paramsErr != nil {
		s.reply(id, nil, &rpcError{Code: codeInvalidParams, Message: "the params are wrong: " + paramsErr.Error()})
		return
	}
	modern, fail := s.checkVersion(m.Method, p)
	if fail != nil {
		s.reply(id, nil, fail)
		return
	}
	switch m.Method {
	case "initialize":
		s.handshake = true
		speak := handshakeVersions[0]
		if slices.Contains(handshakeVersions, p.ProtocolVersion) {
			speak = p.ProtocolVersion
		}
		s.reply(id, map[string]any{
			"protocolVersion": speak, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": s.info, "instructions": instructions,
		}, nil)
	case "ping":
		s.reply(id, map[string]any{}, nil)
	case "server/discover":
		s.reply(id, s.result(modern, map[string]any{
			"supportedVersions": []string{version}, "capabilities": map[string]any{"tools": map[string]any{}}, "instructions": instructions,
			"ttlMs": toolsTTL, "cacheScope": "public",
		}), nil)
	case "tools/list":
		out := map[string]any{"tools": list()}
		if modern {
			out["ttlMs"], out["cacheScope"] = toolsTTL, "public"
		}
		s.reply(id, s.result(modern, out), nil)
	case "tools/call":
		t, ok := findTool(p.Name)
		if !ok {
			s.reply(id, nil, &rpcError{Code: codeInvalidParams, Message: "Unknown tool: " + p.Name})
			return
		}
		s.call(ctx, id, modern, t, p.Arguments)
	default:
		s.reply(id, nil, &rpcError{Code: codeUnknownMethod, Message: "Unknown method: " + m.Method})
	}
}

func isID(id json.RawMessage) bool {
	return len(id) > 0 && (id[0] == '"' || id[0] == '-' || id[0] >= '0' && id[0] <= '9')
}

// checkVersion tells a request that says which protocol it speaks from one after a handshake.
func (s *server) checkVersion(method string, p params) (modern bool, _ *rpcError) {
	raw, says := p.Meta[metaVersion]
	if !says {
		if s.handshake && method != "server/discover" || method == "initialize" || method == "ping" {
			return false, nil
		}
		return false, &rpcError{Code: codeInvalidParams, Message: "_meta needs " + metaVersion + "; older clients start with initialize"}
	}
	var speaks string
	if err := json.Unmarshal(raw, &speaks); err != nil {
		return false, &rpcError{Code: codeInvalidParams, Message: metaVersion + " must be a string"}
	}
	if speaks != version {
		return false, &rpcError{Code: codeUnsupportedVersion, Message: "Unsupported protocol version", Data: map[string]any{
			"supported": []string{version}, "requested": speaks,
		}}
	}
	if raw := p.Meta[metaCapabilities]; len(raw) == 0 || raw[0] != '{' {
		return false, &rpcError{Code: codeInvalidParams, Message: "_meta needs " + metaCapabilities}
	}
	if method == "initialize" || method == "ping" {
		return false, &rpcError{Code: codeUnknownMethod, Message: method + " isn't part of " + version}
	}
	return true, nil
}

// result adds what every result has since there is no handshake.
func (s *server) result(modern bool, out map[string]any) map[string]any {
	if modern {
		out["resultType"] = "complete"
		out["_meta"] = map[string]any{metaServer: s.info}
	}
	return out
}

// call runs a tool on its own goroutine, so that others and a cancellation get through meanwhile.
func (s *server) call(ctx context.Context, id json.RawMessage, modern bool, t tool, args json.RawMessage) {
	ctx, cancel := context.WithCancel(ctx)
	key := string(id)
	s.mu.Lock()
	_, taken := s.running[key]
	if !taken {
		s.running[key] = &cancel
	}
	s.mu.Unlock()
	if taken {
		cancel()
		s.reply(id, nil, &rpcError{Code: codeInvalidRequest, Message: "a request with this id is still running"})
		return
	}
	s.calls.Go(func() {
		defer cancel()
		text, err := s.run(ctx, t, args)
		out := map[string]any{"isError": err != nil}
		if err != nil {
			text = err.Error()
		}
		out["content"] = []map[string]string{{"type": "text", "text": text}}

		s.mu.Lock()
		wanted := s.running[key] == &cancel // after a cancellation, the id may belong to another call
		if wanted {
			delete(s.running, key)
		}
		s.mu.Unlock()
		if wanted {
			s.reply(id, s.result(modern, out), nil)
		}
	})
}

// cancel stops a call. It then gets no answer.
func (s *server) cancel(id json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stop, ok := s.running[string(id)]; ok {
		delete(s.running, string(id))
		(*stop)()
	}
}

// reply writes a result or, if fail isn't nil, an error. An error about a message whose id can't be
// read has none.
func (s *server) reply(id json.RawMessage, result any, fail *rpcError) {
	out := map[string]any{"jsonrpc": "2.0"}
	if id != nil {
		out["id"] = id
	}
	if fail == nil {
		out["result"] = result
	} else {
		out["error"] = fail
	}
	line, err := json.Marshal(out)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && s.outErr == nil {
		_, err = s.out.Write(append(line, '\n'))
	}
	if err != nil && s.outErr == nil {
		s.outErr = fmt.Errorf("write message: %w", err)
	}
}

func (s *server) writeError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outErr
}
