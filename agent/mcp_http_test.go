package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// httpFake is a Streamable HTTP MCP server for tests.
type httpFake struct {
	sse bool // answer requests with an SSE stream (with a ping first) instead of JSON

	mu          sync.Mutex
	sessions    map[string]bool
	nextSession int
	inits       int
	deleted     []string
	pinged      bool                   // the client answered our ping
	cancelled   bool                   // notifications/cancelled arrived
	headers     map[string]http.Header // method → headers of its last request
	status      int                    // if set, every POST gets this status
	location    string                 // for a redirect status
}

func newHTTPFake() *httpFake {
	return &httpFake{sessions: map[string]bool{}, headers: map[string]http.Header{}}
}

func (f *httpFake) forgetSessions() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = map[string]bool{}
}

func (f *httpFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	status, location := f.status, f.location
	f.mu.Unlock()
	if r.Method == http.MethodDelete {
		f.mu.Lock()
		f.deleted = append(f.deleted, r.Header.Get("Mcp-Session-Id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	if status != 0 {
		if location != "" {
			w.Header().Set("Location", location)
		}
		http.Error(w, "nope", status)
		return
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"params"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.headers[msg.Method] = r.Header.Clone()
	if msg.Method != "initialize" && !f.sessions[r.Header.Get("Mcp-Session-Id")] {
		f.mu.Unlock()
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	switch {
	case msg.Method == "" && string(msg.ID) == `"ping-1"`: // the client's answer to our ping
		f.pinged = true
	case msg.Method == "notifications/cancelled":
		f.cancelled = true
	}
	f.mu.Unlock()
	if msg.Method == "" || strings.HasPrefix(msg.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	var result any
	switch msg.Method {
	case "initialize":
		f.mu.Lock()
		f.inits++
		f.nextSession++
		id := fmt.Sprintf("s%d", f.nextSession)
		f.sessions[id] = true
		f.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", id)
		result = map[string]any{
			"protocolVersion": "2025-11-25",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "http-fake", "version": "1.0"},
		}
	case "tools/list":
		result = map[string]any{"tools": []map[string]any{
			{"name": "echo", "description": "Echo", "inputSchema": map[string]any{"type": "object"}},
			{"name": "slow", "description": "Never answers", "inputSchema": map[string]any{"type": "object"}},
		}}
	case "tools/call":
		if msg.Params.Name == "slow" {
			<-r.Context().Done()
			return
		}
		var args struct{ Message string }
		json.Unmarshal(msg.Params.Arguments, &args)
		result = map[string]any{"content": []map[string]any{{"type": "text", "text": "echo: " + args.Message}}}
	default:
		result = nil
	}
	resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	if !f.sse {
		w.Header().Set("Content-Type", "application/json")
		w.Write(resp)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	fmt.Fprint(w, ": a comment\n\n")
	fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\n")
	fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"ping-1\",\"method\":\"ping\"}\n\n")
	fl.Flush()
	time.Sleep(50 * time.Millisecond) // give the client time to answer the ping
	fmt.Fprintf(w, "id: 7\r\ndata: %s\r\n\r\n", resp)
	fl.Flush()
}

func connectFake(t *testing.T, f *httpFake, headers map[string]string) (*MCPClient, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := ConnectMCP(context.Background(), "remote", srv.URL+"/mcp", headers, nil, MCPOAuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func TestMCPHTTPJSON(t *testing.T) {
	f := newHTTPFake()
	c, _ := connectFake(t, f, map[string]string{"Authorization": "Bearer tok"})
	if c.ServerName != "http-fake" || c.Protocol != "2025-11-25" {
		t.Errorf("handshake: %+v", c)
	}
	tools, err := c.ListTools(context.Background())
	if err != nil || len(tools) != 2 {
		t.Fatalf("tools: %v %v", tools, err)
	}
	out, err := c.CallTool(context.Background(), "echo", json.RawMessage(`{"message":"hi"}`))
	if err != nil || out != "echo: hi" {
		t.Fatalf("call: %q %v", out, err)
	}
	f.mu.Lock()
	init, call := f.headers["initialize"], f.headers["tools/call"]
	f.mu.Unlock()
	if init.Get("Authorization") != "Bearer tok" || call.Get("Authorization") != "Bearer tok" {
		t.Error("configured headers must go with every request")
	}
	if init.Get("MCP-Protocol-Version") != "" || call.Get("MCP-Protocol-Version") != "2025-11-25" {
		t.Errorf("protocol header: initialize %q, call %q", init.Get("MCP-Protocol-Version"), call.Get("MCP-Protocol-Version"))
	}
	if call.Get("Mcp-Session-Id") != "s1" || !strings.Contains(call.Get("Accept"), "text/event-stream") {
		t.Errorf("session / accept headers: %v", call)
	}
	if c.Exited() || c.gone() {
		t.Error("a remote client never counts as exited")
	}
	c.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deleted) != 1 || f.deleted[0] != "s1" {
		t.Errorf("Close should DELETE the session, got %v", f.deleted)
	}
}

func TestMCPHTTPSSE(t *testing.T) {
	f := newHTTPFake()
	f.sse = true
	c, _ := connectFake(t, f, nil)
	defer c.Close()
	out, err := c.CallTool(context.Background(), "echo", json.RawMessage(`{"message":"streamed"}`))
	if err != nil || out != "echo: streamed" {
		t.Fatalf("call: %q %v", out, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.pinged {
		t.Error("a ping inside the stream must be answered")
	}
}

func TestMCPHTTPSessionExpired(t *testing.T) {
	f := newHTTPFake()
	c, _ := connectFake(t, f, nil)
	defer c.Close()
	f.forgetSessions()
	out, err := c.CallTool(context.Background(), "echo", json.RawMessage(`{"message":"again"}`))
	if err != nil || out != "echo: again" {
		t.Fatalf("call after the session expired: %q %v", out, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inits != 2 || f.headers["tools/call"].Get("Mcp-Session-Id") != "s2" {
		t.Errorf("expected a new session: inits %d, session %q", f.inits, f.headers["tools/call"].Get("Mcp-Session-Id"))
	}
}

func TestMCPHTTPErrors(t *testing.T) {
	f := newHTTPFake()
	c, _ := connectFake(t, f, nil)
	defer c.Close()
	for _, tc := range []struct {
		status   int
		location string
		want     string
	}{
		{http.StatusUnauthorized, "", "put it in \"headers\""},
		{http.StatusFound, "https://elsewhere.example/mcp", "redirects to https://elsewhere.example/mcp"},
		{http.StatusInternalServerError, "", "500 Internal Server Error: nope"},
	} {
		f.mu.Lock()
		f.status, f.location = tc.status, tc.location
		f.mu.Unlock()
		_, err := c.CallTool(context.Background(), "echo", json.RawMessage(`{}`))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("status %d: got %v, want %q", tc.status, err, tc.want)
		}
	}
	// A connection that fails outright.
	if _, err := ConnectMCP(context.Background(), "x", "http://127.0.0.1:1/mcp", nil, nil, MCPOAuthConfig{}); err == nil {
		t.Error("connecting to a closed port must fail")
	}
	f.mu.Lock()
	f.status = http.StatusUnauthorized
	f.mu.Unlock()
	srv := httptest.NewServer(f)
	defer srv.Close()
	if _, err := ConnectMCP(context.Background(), "x", srv.URL, map[string]string{"Authorization": "Bearer bad"}, nil, MCPOAuthConfig{}); err == nil || !strings.Contains(err.Error(), "was not accepted") {
		t.Errorf("401 at connect: %v", err)
	}
}

func TestMCPHTTPCancel(t *testing.T) {
	f := newHTTPFake()
	c, _ := connectFake(t, f, nil)
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := c.CallTool(ctx, "slow", json.RawMessage(`{}`))
	if !errors.Is(err, context.Canceled) || time.Since(start) > 3*time.Second {
		t.Fatalf("got %v after %v", err, time.Since(start))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.cancelled {
		t.Error("the server should be told the request was cancelled")
	}
}

func TestCheckMCPURL(t *testing.T) {
	for u, ok := range map[string]bool{
		"https://mcp.example.com/mcp": true,
		"http://localhost:3001/mcp":   true,
		"http://127.0.0.1:3001/mcp":   true,
		"http://[::1]:3001/mcp":       true,
		"http://mcp.example.com/mcp":  false, // tokens in clear text
		"http://10.0.0.5/mcp":         false,
		"ftp://mcp.example.com":       false,
		"mcp.example.com/mcp":         false,
		"":                            false,
	} {
		if err := checkMCPURL(u); (err == nil) != ok {
			t.Errorf("checkMCPURL(%q) = %v, want ok=%v", u, err, ok)
		}
	}
}

func TestMCPRemote(t *testing.T) {
	env := map[string]string{"TOKEN": "secret", "HOST": "mcp.example.com"}
	getenv := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	s := MCPServerConfig{URL: "https://${HOST}/mcp", Headers: map[string]string{"Authorization": "Bearer ${TOKEN}"}}
	url, headers, _, err := MCPRemote(s, getenv)
	if err != nil || url != "https://mcp.example.com/mcp" || headers["Authorization"] != "Bearer secret" {
		t.Errorf("got %q %v %v", url, headers, err)
	}
	s.Headers["X-Key"] = "${MISSING}"
	if _, _, _, err := MCPRemote(s, getenv); err == nil || !strings.Contains(err.Error(), "header X-Key: MISSING is not set") {
		t.Errorf("missing variable: %v", err)
	}
	if _, _, _, err := MCPRemote(MCPServerConfig{URL: "http://mcp.example.com/mcp"}, getenv); err == nil {
		t.Error("plain http to a remote host must be refused")
	}
}
