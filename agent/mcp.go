package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MCP client: starts an MCP server as a child process and talks JSON-RPC 2.0 to it over stdin/stdout,
// or connects to a remote one over HTTP (mcp_http.go). Over stdio:
// one JSON message per line (the stdio transport). Only what tools need is implemented: the
// initialize handshake, tools/list, tools/call, cancellation, and answering the server's ping.
// See "MCP" in docs/implementation.md.

// mcpProtocolVersion is the version we ask for. Servers may answer with an older one they support;
// the handshake-based versions below share the same tools API, so we accept any of them.
// (2026-07-28 dropped the initialize handshake altogether; servers that only speak it are not supported.)
const mcpProtocolVersion = "2025-11-25"

var mcpVersions = map[string]bool{"2025-11-25": true, "2025-06-18": true, "2025-03-26": true, "2024-11-05": true}

const (
	mcpStartTimeout = 30 * time.Second // initialize + tools/list
	mcpCallTimeout  = 60 * time.Second // one tools/call
	mcpMaxLine      = 16 << 20         // longest message we accept from a server
)

// rpcMessage is any JSON-RPC 2.0 message: request (method + id), notification (method, no id) or response (id + result/error).
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%s (code %d)", e.Message, e.Code) }

// MCPTool is one tool as the server describes it.
type MCPTool struct {
	Name        string              `json:"name"`
	Title       string              `json:"title"`
	Description string              `json:"description"`
	InputSchema map[string]any      `json:"inputSchema"`
	Annotations *MCPToolAnnotations `json:"annotations"`
}

// MCPToolAnnotations are hints the server gives about a tool. They come from the server, so the
// agent shows them but does not rely on them (only the user's auto_approve skips confirmation).
type MCPToolAnnotations struct {
	ReadOnlyHint    *bool `json:"readOnlyHint"`
	DestructiveHint *bool `json:"destructiveHint"`
	IdempotentHint  *bool `json:"idempotentHint"`
	OpenWorldHint   *bool `json:"openWorldHint"`
}

// MCPClient is a connection to one running MCP server.
type MCPClient struct {
	Name          string // the server's name in mcp.json
	ServerName    string // what the server calls itself (serverInfo.name)
	ServerVersion string
	Protocol      string   // the protocol version agreed on
	Capabilities  []string // what the server declared (tools, resources, prompts, …), sorted
	Instructions  string   // optional usage notes the server sends in initialize

	http *mcpHTTP // set for a remote server (Streamable HTTP); the fields below are for stdio

	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stopProc  context.CancelFunc // kills the process group (see killGroup)
	exited    chan struct{}      // closed when the process has exited
	readerEnd chan struct{}      // closed when stdout is finished

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan rpcMessage
	readErr error
}

// StartMCP starts the server process and performs the handshake. stderr receives the server's log output.
func StartMCP(ctx context.Context, name, dir string, command string, args, env []string, stderr io.Writer) (*MCPClient, error) {
	procCtx, stop := context.WithCancel(context.Background()) // the process outlives ctx; Close stops it
	cmd := exec.CommandContext(procCtx, command, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stderr = stderr
	cmd.WaitDelay = 2 * time.Second
	killGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stop()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		stop()
		return nil, err
	}
	c := &MCPClient{
		Name: name, cmd: cmd, stdin: stdin, stopProc: stop,
		exited: make(chan struct{}), readerEnd: make(chan struct{}),
		pending: map[int64]chan rpcMessage{},
	}
	go func() { _ = cmd.Wait(); close(c.exited) }()
	go c.read(stdout)

	ctx, cancel := context.WithTimeout(ctx, mcpStartTimeout)
	defer cancel()
	if err := c.initialize(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *MCPClient) initialize(ctx context.Context) error {
	raw, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{}, // tools only: we offer the server nothing (no sampling, roots, …)
		"clientInfo":      map[string]any{"name": "example-agent", "version": "0.1"},
	})
	if err != nil {
		var re *rpcError
		if errors.As(err, &re) && re.Code == -32601 {
			return fmt.Errorf("initialize: %w; the server may only speak the 2026-07-28 protocol, which is not supported", err)
		}
		return fmt.Errorf("initialize: %w", err)
	}
	var res struct {
		ProtocolVersion string                         `json:"protocolVersion"`
		Capabilities    map[string]json.RawMessage     `json:"capabilities"`
		ServerInfo      struct{ Name, Version string } `json:"serverInfo"`
		Instructions    string                         `json:"instructions"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("initialize: bad result: %w", err)
	}
	if !mcpVersions[res.ProtocolVersion] {
		return fmt.Errorf("server wants protocol version %q, which this client does not support", res.ProtocolVersion)
	}
	if _, ok := res.Capabilities["tools"]; !ok {
		return errors.New("server offers no tools")
	}
	var caps []string
	for k := range res.Capabilities {
		caps = append(caps, k)
	}
	sort.Strings(caps)
	c.mu.Lock() // a remote server's session can be renewed while other calls run
	c.Protocol, c.ServerName, c.ServerVersion = res.ProtocolVersion, res.ServerInfo.Name, res.ServerInfo.Version
	c.Instructions, c.Capabilities = res.Instructions, caps
	c.mu.Unlock()
	return c.notify("notifications/initialized", nil)
}

// ListTools returns all of the server's tools, following nextCursor across pages.
func (c *MCPClient) ListTools(ctx context.Context) ([]MCPTool, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpStartTimeout)
	defer cancel()
	var all []MCPTool
	cursor := ""
	for page := 0; page < 100; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		var res struct {
			Tools      []MCPTool `json:"tools"`
			NextCursor string    `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("tools/list: bad result: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			return all, nil
		}
		cursor = res.NextCursor
	}
	return nil, errors.New("tools/list: too many pages")
}

// CallTool runs one tool and turns its result into text for the model.
// A result with isError is returned as an error, like any failed tool.
func (c *MCPClient) CallTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	text, isError, err := mcpResultText(raw)
	if err != nil {
		return "", err
	}
	if isError {
		return "", errors.New(clip(text))
	}
	return clip(text), nil
}

// mcpResultText flattens a tools/call result's content into text.
func mcpResultText(raw json.RawMessage) (string, bool, error) {
	var res struct {
		ResultType string `json:"resultType"`
		IsError    bool   `json:"isError"`
		Content    []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			URI      string `json:"uri"`
			Name     string `json:"name"`
			MimeType string `json:"mimeType"`
			Resource *struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"resource"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", false, fmt.Errorf("bad tools/call result: %w", err)
	}
	if res.ResultType != "" && res.ResultType != "complete" {
		return "", false, fmt.Errorf("the server asked for more input (resultType %q), which this client does not support", res.ResultType)
	}
	var parts []string
	for _, item := range res.Content {
		switch item.Type {
		case "text":
			parts = append(parts, item.Text)
		case "image", "audio":
			parts = append(parts, fmt.Sprintf("[%s omitted (%s)]", item.Type, item.MimeType))
		case "resource_link":
			parts = append(parts, fmt.Sprintf("[resource %s: %s]", item.Name, item.URI))
		case "resource":
			if item.Resource != nil && item.Resource.Text != "" {
				parts = append(parts, item.Resource.Text)
			} else if item.Resource != nil {
				parts = append(parts, "[binary resource omitted: "+item.Resource.URI+"]")
			}
		default:
			parts = append(parts, "[unsupported content type "+item.Type+"]")
		}
	}
	if len(parts) == 0 && len(res.StructuredContent) > 0 {
		parts = append(parts, string(res.StructuredContent))
	}
	text := strings.Join(parts, "\n")
	if text == "" {
		text = "(no output)"
	}
	return text, res.IsError, nil
}

// call sends a request and waits for its response, the context, or the server's exit.
// If ctx ends first, the server is told to cancel the request.
func (c *MCPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.http != nil {
		return c.httpCall(ctx, method, params)
	}
	c.mu.Lock()
	if c.readErr != nil {
		c.mu.Unlock()
		return nil, c.readErr
	}
	c.nextID++
	id := c.nextID
	ch := make(chan rpcMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	idRaw := json.RawMessage(strconv.FormatInt(id, 10))
	if err := c.send(rpcMessage{JSONRPC: "2.0", ID: idRaw, Method: method, Params: params}); err != nil {
		return nil, err
	}
	select {
	case msg := <-ch:
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	case <-c.readerEnd:
		return nil, c.err()
	case <-ctx.Done():
		if method != "initialize" { // the spec says initialize must not be cancelled
			_ = c.notify("notifications/cancelled", map[string]any{"requestId": id, "reason": ctx.Err().Error()})
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("MCP server %s did not answer %s in time", c.Name, method)
		}
		return nil, ctx.Err()
	}
}

func (c *MCPClient) notify(method string, params any) error {
	if c.http != nil {
		ctx, cancel := context.WithTimeout(context.Background(), mcpStartTimeout)
		defer cancel()
		return c.httpNotify(ctx, method, params)
	}
	return c.send(rpcMessage{JSONRPC: "2.0", Method: method, Params: params})
}

// send writes one message as one line. json.Marshal never emits raw newlines, as the transport requires.
func (c *MCPClient) send(msg rpcMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.stdin.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("MCP server %s: %w", c.Name, err)
	}
	return nil
}

// read handles everything the server writes: responses go to the waiting call, a ping is answered,
// other requests are refused (we declared no client capabilities), notifications are ignored.
func (c *MCPClient) read(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), mcpMaxLine)
	for sc.Scan() {
		var msg rpcMessage
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			continue // not a JSON-RPC message; a well-behaved server never does this
		}
		switch {
		case msg.Method != "" && len(msg.ID) > 0: // a request from the server
			reply := rpcMessage{JSONRPC: "2.0", ID: msg.ID}
			if msg.Method == "ping" {
				reply.Result = json.RawMessage("{}")
			} else {
				reply.Error = &rpcError{Code: -32601, Message: "method not supported by this client: " + msg.Method}
			}
			_ = c.send(reply)
		case msg.Method != "": // a notification: nothing we need to act on
		default:
			id, err := strconv.ParseInt(string(msg.ID), 10, 64)
			if err != nil {
				continue
			}
			c.mu.Lock()
			ch := c.pending[id]
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		}
	}
	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	c.mu.Lock()
	c.readErr = fmt.Errorf("MCP server %s exited (%v)", c.Name, err)
	c.mu.Unlock()
	close(c.readerEnd)
}

func (c *MCPClient) err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readErr
}

// Close shuts the server down: close its stdin (a well-behaved server exits on EOF), wait briefly,
// then kill its process group.
func (c *MCPClient) Close() {
	if c.http != nil {
		c.http.close(c.protocol())
		return
	}
	_ = c.stdin.Close()
	select {
	case <-c.exited:
	case <-time.After(2 * time.Second):
		c.stopProc()
		select {
		case <-c.exited:
		case <-time.After(2 * time.Second):
		}
	}
	c.stopProc()
}

// Exited reports whether the server process has ended (never, for a remote server).
func (c *MCPClient) Exited() bool {
	select {
	case <-c.exited:
		return true
	default:
		return false
	}
}
