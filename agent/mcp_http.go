package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The Streamable HTTP transport: every message is a POST to one URL; the answer is a JSON body or an
// SSE stream. See "Remote servers over HTTP" in docs/implementation.md.

// mcpHTTP is the HTTP side of an MCPClient.
type mcpHTTP struct {
	url     string
	headers map[string]string // from mcp.json, ${VAR} already resolved
	client  *http.Client

	auth *oauthSession // set when the server may need an OAuth sign-in (no Authorization header configured)

	mu      sync.Mutex
	session string // Mcp-Session-Id, once the server assigned one

	reinit sync.Mutex // one new session at a time
}

// errSessionGone means the server no longer knows our session (404): start a new one.
var errSessionGone = errors.New("the server ended the session")

// ConnectMCP connects to a remote server over Streamable HTTP and performs the handshake.
// url, headers and oc are already resolved (see MCPRemote). With auth set and no Authorization
// header configured, a server that answers 401 is signed in to with OAuth (asking the user first).
func ConnectMCP(ctx context.Context, name, url string, headers map[string]string, auth *MCPOAuth, oc MCPOAuthConfig) (*MCPClient, error) {
	if err := checkMCPURL(url); err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone() // keeps HTTPS_PROXY / NO_PROXY
	h := &mcpHTTP{
		url: url, headers: headers,
		client: &http.Client{
			Transport: tr,
			// Not following redirects keeps headers (tokens) from going to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	c := &MCPClient{
		Name: name, http: h,
		exited: make(chan struct{}), readerEnd: make(chan struct{}), // never closed: no process
		pending: map[int64]chan rpcMessage{},
	}
	if auth != nil && !hasAuthorization(headers) {
		h.auth = newOAuthSession(auth, name, url, oc)
	}
	err := c.initializeWithin(ctx)
	var si *errSignIn
	if errors.As(err, &si) && h.auth != nil {
		// The sign-in waits for the user, so it is not bound by the handshake's timeout.
		if err = h.auth.signIn(ctx, si.wwwAuth); err == nil {
			err = c.initializeWithin(ctx)
		}
		if err != nil {
			err = fmt.Errorf("sign-in: %w", err)
		}
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *MCPClient) initializeWithin(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, mcpStartTimeout)
	defer cancel()
	return c.initialize(ctx)
}

// AuthStatus says how the client authenticates, for -mcp: "" for none (or stdio).
func (c *MCPClient) AuthStatus() string {
	switch {
	case c.http == nil:
		return ""
	case c.http.auth != nil:
		return c.http.auth.status()
	case hasAuthorization(c.http.headers):
		return "Authorization header from " + MCPConfigFile
	}
	return ""
}

// SignedIn reports whether the client has an OAuth token. ok is false when the server does not use
// OAuth sign-in (stdio, or an Authorization header from the config).
func (c *MCPClient) SignedIn() (signedIn, ok bool) {
	if c.http == nil || c.http.auth == nil {
		return false, false
	}
	c.http.auth.mu.Lock()
	defer c.http.auth.mu.Unlock()
	return c.http.auth.has, true
}

// Logout signs out of an OAuth server: the token is dropped here and from the token file, and
// revoked at the authorization server when it allows. The note says what happened at the server.
func (c *MCPClient) Logout(ctx context.Context) (note string, err error) {
	switch {
	case c.http == nil:
		return "", fmt.Errorf("%s runs locally (stdio); there is no sign-in", c.Name)
	case c.http.auth == nil && hasAuthorization(c.http.headers):
		return "", fmt.Errorf("%s uses the Authorization header from %s; remove it there to stop sending it", c.Name, MCPConfigFile)
	case c.http.auth == nil:
		return "", fmt.Errorf("%s does not use a sign-in", c.Name)
	}
	return c.http.auth.logout(ctx)
}

// checkMCPURL allows https, and plain http only to this machine.
func checkMCPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("bad url %q", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("plain http is only allowed to this machine (localhost); use https for %s", u.Host)
	}
	return fmt.Errorf("url %q: the scheme must be https (or http to localhost)", raw)
}

// httpCall sends a request and returns its result. When the server has dropped our session, a new
// one is started and the request is sent once more: the server did not accept it the first time.
func (c *MCPClient) httpCall(ctx context.Context, method string, params any) (json.RawMessage, error) {
	res, err := c.httpRoundTrip(ctx, method, params)
	var si *errSignIn
	if errors.As(err, &si) && c.http.auth != nil && c.http.auth.refresh(ctx) == nil {
		res, err = c.httpRoundTrip(ctx, method, params) // the token had expired; it is renewed now
	}
	if errors.As(err, &si) && method != "initialize" && c.http.auth != nil && c.http.auth.signedOut() {
		return nil, fmt.Errorf("you signed out of MCP server %s with /logout; restart the agent to sign in again", c.Name)
	}
	if errors.As(err, &si) && method != "initialize" {
		return nil, fmt.Errorf("MCP server %s no longer accepts the sign-in, and it could not be renewed; restart the agent to sign in again", c.Name)
	}
	if errors.Is(err, errSessionGone) && method != "initialize" {
		if err := c.newSession(ctx); err != nil {
			return nil, fmt.Errorf("MCP server %s ended the session, and a new one could not be started: %w", c.Name, err)
		}
		res, err = c.httpRoundTrip(ctx, method, params)
	}
	return res, err
}

// newSession runs the handshake again, unless another call already did.
func (c *MCPClient) newSession(ctx context.Context) error {
	c.http.reinit.Lock()
	defer c.http.reinit.Unlock()
	c.http.mu.Lock()
	gone := c.http.session == ""
	c.http.mu.Unlock()
	if !gone {
		return nil // another call has started a new session meanwhile
	}
	return c.initialize(ctx)
}

func (c *MCPClient) httpRoundTrip(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	idRaw := json.RawMessage(strconv.FormatInt(id, 10))

	protocol := c.protocol()
	if method == "initialize" {
		protocol = "" // the version is what initialize agrees on
	}
	resp, err := c.http.post(ctx, rpcMessage{JSONRPC: "2.0", ID: idRaw, Method: method, Params: params}, protocol)
	if err != nil {
		if ctx.Err() != nil {
			if method != "initialize" {
				c.cancelRemote(id, ctx.Err())
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("MCP server %s did not answer %s in time", c.Name, method)
			}
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("MCP server %s: %w", c.Name, err)
	}
	defer resp.Body.Close()
	if err := c.httpStatus(resp, method); err != nil {
		return nil, err
	}
	if method == "initialize" {
		c.http.mu.Lock()
		c.http.session = resp.Header.Get("Mcp-Session-Id")
		c.http.mu.Unlock()
	}

	var msg rpcMessage
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	switch strings.TrimSpace(strings.ToLower(mediaType)) {
	case "application/json":
		data, err := io.ReadAll(io.LimitReader(resp.Body, mcpMaxLine+1))
		if err != nil {
			return nil, c.readFailed(ctx, id, method, err)
		}
		if len(data) > mcpMaxLine {
			return nil, fmt.Errorf("MCP server %s: response to %s is too large", c.Name, method)
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, fmt.Errorf("MCP server %s: bad response to %s: %w", c.Name, method, err)
		}
	case "text/event-stream":
		if msg, err = c.readStream(ctx, resp.Body, idRaw); err != nil {
			return nil, c.readFailed(ctx, id, method, err)
		}
	default:
		return nil, fmt.Errorf("MCP server %s: unexpected response type %q to %s", c.Name, resp.Header.Get("Content-Type"), method)
	}
	if string(msg.ID) != string(idRaw) {
		return nil, fmt.Errorf("MCP server %s: response to %s has the wrong id %s", c.Name, method, msg.ID)
	}
	if msg.Error != nil {
		return nil, msg.Error
	}
	return msg.Result, nil
}

// readFailed turns an error while reading the answer into the same errors as for the request itself.
func (c *MCPClient) readFailed(ctx context.Context, id int64, method string, err error) error {
	if ctx.Err() != nil {
		if method != "initialize" {
			c.cancelRemote(id, ctx.Err())
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("MCP server %s did not answer %s in time", c.Name, method)
		}
		return ctx.Err()
	}
	return fmt.Errorf("MCP server %s: reading the response to %s: %w", c.Name, method, err)
}

// cancelRemote tells the server to stop a request we gave up on. Best effort, with its own short timeout.
func (c *MCPClient) cancelRemote(id int64, reason error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.httpNotify(ctx, "notifications/cancelled", map[string]any{"requestId": id, "reason": reason.Error()})
}

// httpStatus turns an unsuccessful HTTP answer into an error that says what to do about it.
func (c *MCPClient) httpStatus(resp *http.Response, method string) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	body := strings.TrimSpace(string(snippet))
	switch {
	case resp.StatusCode == http.StatusNotFound && c.hasSession():
		c.http.mu.Lock()
		c.http.session = ""
		c.http.mu.Unlock()
		return errSessionGone
	case resp.StatusCode == http.StatusUnauthorized && c.http.auth != nil:
		return &errSignIn{wwwAuth: resp.Header.Get("WWW-Authenticate")}
	case (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && hasAuthorization(c.http.headers):
		return fmt.Errorf("MCP server %s refused %s (%s): the Authorization header in %s was not accepted; check the token, or remove the header to sign in with OAuth instead", c.Name, method, resp.Status, MCPConfigFile)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("MCP server %s refused %s (%s). If the server accepts a token, put it in \"headers\" in %s", c.Name, method, resp.Status, MCPConfigFile)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return fmt.Errorf("MCP server %s redirects to %s (%s); redirects are not followed, put that URL in %s", c.Name, resp.Header.Get("Location"), resp.Status, MCPConfigFile)
	}
	if body != "" {
		return fmt.Errorf("MCP server %s answered %s with %s: %s", c.Name, method, resp.Status, clip(body))
	}
	return fmt.Errorf("MCP server %s answered %s with %s", c.Name, method, resp.Status)
}

func (c *MCPClient) hasSession() bool {
	c.http.mu.Lock()
	defer c.http.mu.Unlock()
	return c.http.session != ""
}

// readStream reads Server-Sent Events until the response with id arrives. Server requests on the way
// (ping) are answered; notifications are ignored.
func (c *MCPClient) readStream(ctx context.Context, body io.Reader, id json.RawMessage) (rpcMessage, error) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), mcpMaxLine)
	var data []string
	event := ""
	dispatch := func() (rpcMessage, bool) {
		defer func() { data, event = nil, "" }()
		if len(data) == 0 || (event != "" && event != "message") {
			return rpcMessage{}, false
		}
		var msg rpcMessage
		if json.Unmarshal([]byte(strings.Join(data, "\n")), &msg) != nil {
			return rpcMessage{}, false
		}
		switch {
		case msg.Method != "" && len(msg.ID) > 0:
			c.answerServer(ctx, msg)
		case msg.Method == "" && string(msg.ID) == string(id):
			return msg, true
		}
		return rpcMessage{}, false
	}
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch {
		case line == "":
			if msg, ok := dispatch(); ok {
				return msg, nil
			}
		case field == "data":
			data = append(data, value)
		case field == "event":
			event = value
		} // "id", "retry" and ":" comments are not needed
	}
	if msg, ok := dispatch(); ok { // a last event without the closing blank line
		return msg, nil
	}
	if err := sc.Err(); err != nil {
		return rpcMessage{}, err
	}
	return rpcMessage{}, errors.New("the stream ended before the response")
}

// answerServer answers a request the server sent inside a stream: ping, or "not supported".
func (c *MCPClient) answerServer(ctx context.Context, req rpcMessage) {
	reply := rpcMessage{JSONRPC: "2.0", ID: req.ID}
	if req.Method == "ping" {
		reply.Result = json.RawMessage("{}")
	} else {
		reply.Error = &rpcError{Code: -32601, Message: "method not supported by this client: " + req.Method}
	}
	if resp, err := c.http.post(ctx, reply, c.protocol()); err == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
	}
}

// httpNotify sends a notification; the server answers 202 Accepted.
func (c *MCPClient) httpNotify(ctx context.Context, method string, params any) error {
	resp, err := c.http.post(ctx, rpcMessage{JSONRPC: "2.0", Method: method, Params: params}, c.protocol())
	if err != nil {
		return fmt.Errorf("MCP server %s: %w", c.Name, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return c.httpStatus(resp, method)
}

// protocol is the agreed version, sent as MCP-Protocol-Version after the handshake.
func (c *MCPClient) protocol() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Protocol
}

// post sends one JSON-RPC message.
func (h *mcpHTTP) post(ctx context.Context, msg rpcMessage, protocol string) (*http.Response, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	h.setHeaders(req, protocol)
	if h.auth != nil {
		if tok := h.auth.token(ctx); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	return h.client.Do(req)
}

// setHeaders adds the configured headers, then the protocol's own, which take precedence.
func (h *mcpHTTP) setHeaders(req *http.Request, protocol string) {
	keys := make([]string, 0, len(h.headers))
	for k := range h.headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		req.Header.Set(k, h.headers[k])
	}
	h.mu.Lock()
	session := h.session
	h.mu.Unlock()
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	if protocol != "" {
		req.Header.Set("MCP-Protocol-Version", protocol)
	}
}

// close ends the session (DELETE), if the server gave us one. A 405 means the server doesn't allow it.
func (h *mcpHTTP) close(protocol string) {
	h.mu.Lock()
	session := h.session
	h.session = ""
	h.mu.Unlock()
	if session != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if req, err := http.NewRequestWithContext(ctx, http.MethodDelete, h.url, nil); err == nil {
			h.setHeaders(req, protocol)
			req.Header.Set("Mcp-Session-Id", session)
			if resp, err := h.client.Do(req); err == nil {
				resp.Body.Close()
			}
		}
	}
	h.client.CloseIdleConnections()
}
