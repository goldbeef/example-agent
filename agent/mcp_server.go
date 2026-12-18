package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Restarting MCP servers that exited during the run. See "Restarting a server that exited" in
// docs/implementation.md.

const (
	mcpMaxRestarts   = 3                // per server within mcpRestartWindow
	mcpRestartWindow = 10 * time.Minute //
)

// MCPCaller runs a server's tool. *MCPClient and *MCPServer both do.
type MCPCaller interface {
	CallTool(ctx context.Context, name string, args json.RawMessage) (string, error)
}

// MCPServer holds a started server and starts it again, on the next call, if its process has exited.
type MCPServer struct {
	Name string
	// start starts the server again exactly as it was started first (same command, env, directory).
	start func(ctx context.Context) (*MCPClient, error)
	// OnRestart, if set, is told about each restart: before it (err == nil, done == false) and
	// after it (done == true, err = why it failed, or nil).
	OnRestart func(server string, done bool, err error)
	now       func() time.Time

	mu       sync.Mutex
	client   *MCPClient
	restarts []time.Time // when restarts were attempted, within the window
	total    int         // restarts attempted in this run
	gaveUp   error       // set once the limit is reached
	closed   bool
}

// NewMCPServer wraps a started client. start is used for restarts only.
func NewMCPServer(c *MCPClient, start func(ctx context.Context) (*MCPClient, error)) *MCPServer {
	return &MCPServer{Name: c.Name, client: c, start: start, now: time.Now}
}

// Client returns the current client (the latest process).
func (s *MCPServer) Client() *MCPClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

// Status says how the server is doing, for /mcp: "" when it never had to be restarted.
func (s *MCPServer) Status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.gaveUp != nil:
		return fmt.Sprintf("gave up after %d restarts", s.total)
	case s.total == 1:
		return "restarted once"
	case s.total > 1:
		return fmt.Sprintf("restarted %d times", s.total)
	}
	return ""
}

// CallTool runs a tool, restarting the server first if its process has exited. A call during which
// the server exits is not repeated: it may have done part of its work.
func (s *MCPServer) CallTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	c, err := s.ready(ctx)
	if err != nil {
		return "", err
	}
	out, err := c.CallTool(ctx, name, args)
	if err != nil && c.gone() {
		return "", MCPNotRepeated(err)
	}
	return out, err
}

// ready returns a running client, restarting the server if needed.
func (s *MCPServer) ready(ctx context.Context) (*MCPClient, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, fmt.Errorf("MCP server %s is shutting down", s.Name)
	}
	if !s.client.gone() {
		return s.client, nil
	}
	if s.gaveUp != nil {
		return nil, s.gaveUp
	}
	now := s.now()
	recent := s.restarts[:0]
	for _, t := range s.restarts {
		if now.Sub(t) < mcpRestartWindow {
			recent = append(recent, t)
		}
	}
	s.restarts = recent
	if len(s.restarts) >= mcpMaxRestarts {
		s.gaveUp = fmt.Errorf("MCP server %s keeps exiting (restarted %d times within %v); gave up restarting it. See .agent/mcp-%s.log, then restart the agent",
			s.Name, len(s.restarts), mcpRestartWindow, s.Name)
		return nil, s.gaveUp
	}
	s.restarts = append(s.restarts, now)
	s.total++

	s.client.Close() // the process has ended; this releases what is left (process group, pipes)
	if s.OnRestart != nil {
		s.OnRestart(s.Name, false, nil)
	}
	c, err := s.start(ctx)
	if s.OnRestart != nil {
		s.OnRestart(s.Name, true, err)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("MCP server %s had exited and could not be restarted: %w", s.Name, err)
	}
	s.client = c
	return c, nil
}

// Close stops the server; no restarts after this.
func (s *MCPServer) Close() {
	s.mu.Lock()
	s.closed = true
	c := s.client
	s.mu.Unlock()
	c.Close()
}

// gone reports whether the server can no longer answer: its output ended or its process exited.
func (c *MCPClient) gone() bool {
	select {
	case <-c.readerEnd:
		return true
	case <-c.exited:
		return true
	default:
		return false
	}
}

// MCPNotRepeated is the error for a call during which the server exited (err says how). The evals use
// it too, so their fake servers show the model the same text as the CLI.
func MCPNotRepeated(err error) error {
	return fmt.Errorf("%w. The call was not repeated, because it may have partly run. The server is started again when one of its tools is called, so you can call again right away: if the call only reads, call it again now; if it changes something, first check whether the change was made", err)
}
