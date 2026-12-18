package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a fake MCP server: started with FAKE_MCP_SERVER=1 it speaks the
// protocol on stdin/stdout instead of running tests. No Node or network needed.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_MCP_SERVER") != "" {
		fakeMCPServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeMCPServer behaviour depends on FAKE_MCP_MODE: "" (normal), "oldversion", "notools", "nohandshake".
// Every notification it receives is appended to the file FAKE_MCP_LOG.
func fakeMCPServer() {
	mode := os.Getenv("FAKE_MCP_MODE")
	out := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		data, _ := json.Marshal(v)
		out.Write(append(data, '\n'))
		out.Flush()
	}
	reply := func(id json.RawMessage, result any) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	text := func(s string) map[string]any {
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}}
	}
	tool := func(name string) map[string]any {
		return map[string]any{"name": name, "description": "fake " + name,
			"inputSchema": map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object",
				"properties": map[string]any{"msg": map[string]any{"type": "string"}}}}
	}
	fmt.Fprintln(os.Stderr, "fake server ready")

	var pingFor json.RawMessage // the tools/call waiting for our ping's answer
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil {
			continue
		}
		if msg.Method == "" { // a response to our ping
			if string(msg.ID) == `"srv-1"` && string(msg.Result) == "{}" && pingFor != nil {
				reply(pingFor, text("pong ok"))
				pingFor = nil
			}
			continue
		}
		if len(msg.ID) == 0 { // a notification
			if f, err := os.OpenFile(os.Getenv("FAKE_MCP_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				fmt.Fprintf(f, "%s %s\n", msg.Method, msg.Params)
				f.Close()
			}
			continue
		}
		switch msg.Method {
		case "initialize":
			if mode == "nohandshake" {
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "Method not found"}})
				continue
			}
			var p struct{ ProtocolVersion string }
			json.Unmarshal(msg.Params, &p)
			if mode == "oldversion" {
				p.ProtocolVersion = "1999-01-01"
			}
			caps := map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "prompts": map[string]any{}}
			if mode == "notools" {
				caps = map[string]any{}
			}
			reply(msg.ID, map[string]any{"protocolVersion": p.ProtocolVersion, "capabilities": caps,
				"serverInfo": map[string]any{"name": "fake", "version": "1.0"}, "instructions": "Use echo to test."})
		case "tools/list":
			var p struct{ Cursor string }
			json.Unmarshal(msg.Params, &p)
			if p.Cursor == "" {
				echo := tool("echo")
				echo["title"] = "Echo"
				echo["annotations"] = map[string]any{"readOnlyHint": true, "destructiveHint": false}
				reply(msg.ID, map[string]any{"tools": []any{echo, tool("fail"), tool("multi")}, "nextCursor": "p2"})
			} else {
				reply(msg.ID, map[string]any{"tools": []any{tool("slow"), tool("ping_me"), tool("crash"), tool("env"), tool("weird.name")}})
			}
		case "tools/call":
			var p struct {
				Name      string
				Arguments struct{ Msg string }
			}
			json.Unmarshal(msg.Params, &p)
			switch p.Name {
			case "echo":
				reply(msg.ID, text("echo: "+p.Arguments.Msg))
			case "fail":
				reply(msg.ID, map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "boom"}}})
			case "multi":
				reply(msg.ID, map[string]any{"content": []any{
					map[string]any{"type": "text", "text": "hello"},
					map[string]any{"type": "image", "data": "AAAA", "mimeType": "image/png"},
					map[string]any{"type": "resource_link", "name": "doc", "uri": "file:///doc.txt"},
					map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///e.txt", "text": "embedded"}},
				}})
			case "slow": // never answers; the client must cancel
			case "ping_me":
				pingFor = msg.ID
				send(map[string]any{"jsonrpc": "2.0", "id": "srv-1", "method": "ping"})
			case "crash":
				os.Exit(3)
			case "env":
				reply(msg.ID, text("LLM_API_KEY="+os.Getenv("LLM_API_KEY")+" TOKEN="+os.Getenv("TOKEN")))
			case "weird.name":
				reply(msg.ID, text("dot ok"))
			default:
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32602, "message": "Unknown tool: " + p.Name}})
			}
		case "resources/list":
			var p struct{ Cursor string }
			json.Unmarshal(msg.Params, &p)
			if p.Cursor == "" {
				reply(msg.ID, map[string]any{"resources": []any{
					map[string]any{"uri": "file:///readme.md", "name": "readme", "mimeType": "text/markdown"},
				}, "nextCursor": "r2"})
			} else {
				reply(msg.ID, map[string]any{"resources": []any{
					map[string]any{"uri": "db://shop/orders/schema", "name": "orders schema", "description": "Columns of\n the orders table"},
					map[string]any{"uri": "file:///logo.png", "name": "logo", "mimeType": "image/png"},
				}})
			}
		case "resources/templates/list":
			reply(msg.ID, map[string]any{"resourceTemplates": []any{map[string]any{"uriTemplate": "file:///logs/{date}", "name": "logs"}}})
		case "resources/read":
			var p struct{ URI string }
			json.Unmarshal(msg.Params, &p)
			content := func(items ...any) { reply(msg.ID, map[string]any{"contents": items}) }
			switch p.URI {
			case "file:///readme.md":
				content(map[string]any{"uri": p.URI, "mimeType": "text/markdown", "text": "# Readme"})
			case "db://shop/orders/schema":
				content(map[string]any{"uri": p.URI, "text": "id bigint, total_cents int"})
			case "file:///logo.png":
				content(map[string]any{"uri": p.URI, "mimeType": "image/png", "blob": strings.Repeat("A", 4096)})
			case "file:///big":
				content(map[string]any{"uri": p.URI, "text": strings.Repeat("x", 200*1024)})
			case "file:///logs/2026-12-18":
				content(map[string]any{"uri": p.URI, "text": "log a"}, map[string]any{"uri": p.URI + "#2", "text": "log b"})
			default:
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32002, "message": "Resource not found"}})
			}
		case "prompts/list":
			reply(msg.ID, map[string]any{"prompts": []any{
				map[string]any{"name": "review", "description": "Review a file", "arguments": []any{
					map[string]any{"name": "file", "required": true}, map[string]any{"name": "focus"}}},
				map[string]any{"name": "chat", "description": "A short conversation"},
			}})
		case "prompts/get":
			var p struct {
				Name      string
				Arguments map[string]string
			}
			json.Unmarshal(msg.Params, &p)
			msgText := func(role, t string) any {
				return map[string]any{"role": role, "content": map[string]any{"type": "text", "text": t}}
			}
			switch p.Name {
			case "review":
				focus := p.Arguments["focus"]
				if focus == "" {
					focus = "everything"
				}
				reply(msg.ID, map[string]any{"messages": []any{msgText("user", "Review "+p.Arguments["file"]+", focusing on "+focus)}})
			case "chat":
				reply(msg.ID, map[string]any{"messages": []any{msgText("user", "Hi"), msgText("assistant", "Hello"),
					map[string]any{"role": "user", "content": map[string]any{"type": "image", "data": "AA", "mimeType": "image/png"}}}})
			default:
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32602, "message": "Unknown prompt"}})
			}
		default:
			send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "Method not found"}})
		}
	}
}

// startFake starts the fake server and returns the client and the file that records notifications.
func startFake(t *testing.T, mode string, extraEnv ...string) (*MCPClient, string, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	notes := filepath.Join(dir, "notifications.log")
	stderr, err := os.Create(filepath.Join(dir, "stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stderr.Close() })
	env := append(os.Environ(), "FAKE_MCP_SERVER=1", "FAKE_MCP_MODE="+mode, "FAKE_MCP_LOG="+notes)
	env = append(env, extraEnv...)
	c, err := StartMCP(context.Background(), "fake", dir, exe, nil, env, stderr)
	if c != nil {
		t.Cleanup(c.Close)
	}
	return c, notes, err
}

// waitFor polls a file until it contains want.
func waitFor(t *testing.T, path, want string) bool {
	t.Helper()
	for i := 0; i < 100; i++ {
		if data, _ := os.ReadFile(path); strings.Contains(string(data), want) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func TestMCPHandshakeAndList(t *testing.T) {
	c, notes, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Protocol != mcpProtocolVersion || c.ServerName != "fake" || c.ServerVersion != "1.0" {
		t.Errorf("handshake: protocol=%q server=%q %q", c.Protocol, c.ServerName, c.ServerVersion)
	}
	if !waitFor(t, notes, "notifications/initialized") {
		t.Error("the client did not send notifications/initialized")
	}
	tools, err := c.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name)
	}
	if got := strings.Join(names, ","); got != "echo,fail,multi,slow,ping_me,crash,env,weird.name" {
		t.Errorf("tools across both pages = %s", got)
	}
	// Metadata kept for -mcp: capabilities, instructions, a tool's title and annotations.
	if strings.Join(c.Capabilities, ",") != "prompts,resources,tools" || c.Instructions != "Use echo to test." {
		t.Errorf("capabilities=%v instructions=%q", c.Capabilities, c.Instructions)
	}
	if a := tools[0].Annotations; tools[0].Title != "Echo" || a == nil || a.ReadOnlyHint == nil || !*a.ReadOnlyHint ||
		a.DestructiveHint == nil || *a.DestructiveHint || a.IdempotentHint != nil {
		t.Errorf("echo title=%q annotations=%+v", tools[0].Title, a)
	}
}

func TestMCPCallTool(t *testing.T) {
	c, _, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cases := []struct{ tool, args, want, wantErr string }{
		{"echo", `{"msg":"hi"}`, "echo: hi", ""},
		{"echo", ``, "echo: ", ""}, // no arguments are sent as {}
		{"fail", `{}`, "", "boom"},
		{"multi", `{}`, "hello\n[image omitted (image/png)]\n[resource doc: file:///doc.txt]\nembedded", ""},
		{"ping_me", `{}`, "pong ok", ""}, // the server pings us in the middle of the call
		{"weird.name", `{}`, "dot ok", ""},
		{"nope", `{}`, "", "Unknown tool: nope"},
	}
	for _, tc := range cases {
		out, err := c.CallTool(ctx, tc.tool, json.RawMessage(tc.args))
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v, want %q", tc.tool, err, tc.wantErr)
			}
			continue
		}
		if err != nil || out != tc.want {
			t.Errorf("%s: out = %q, err = %v; want %q", tc.tool, out, err, tc.want)
		}
	}
}

// TestMCPCancel: Ctrl+C during a call stops waiting at once and tells the server which request to drop.
func TestMCPCancel(t *testing.T) {
	c, notes, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	start := time.Now()
	_, err = c.CallTool(ctx, "slow", json.RawMessage(`{}`))
	if !errors.Is(err, context.Canceled) || time.Since(start) > 2*time.Second {
		t.Fatalf("err = %v after %v, want a prompt cancellation", err, time.Since(start))
	}
	if !waitFor(t, notes, `notifications/cancelled {"reason":"context canceled","requestId":2}`) {
		data, _ := os.ReadFile(notes)
		t.Errorf("no cancellation for request 2; notifications:\n%s", data)
	}
	// The connection still works afterwards.
	if out, err := c.CallTool(context.Background(), "echo", json.RawMessage(`{"msg":"again"}`)); err != nil || out != "echo: again" {
		t.Errorf("after cancel: %q, %v", out, err)
	}
}

// TestMCPCrash: a server that dies makes calls fail with a clear error instead of hanging.
func TestMCPCrash(t *testing.T) {
	c, _, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.CallTool(context.Background(), "crash", json.RawMessage(`{}`))
	if err == nil || !strings.Contains(err.Error(), "MCP server fake exited") {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.CallTool(context.Background(), "echo", json.RawMessage(`{}`)); err == nil {
		t.Error("calls after a crash must fail")
	}
	for i := 0; i < 100 && !c.Exited(); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if !c.Exited() {
		t.Error("process not reaped")
	}
}

func TestMCPHandshakeFailures(t *testing.T) {
	for mode, want := range map[string]string{
		"oldversion":  `protocol version "1999-01-01"`,
		"notools":     "offers no tools",
		"nohandshake": "2026-07-28",
	} {
		c, _, err := startFake(t, mode)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", mode, err, want)
		}
		if c != nil {
			t.Errorf("%s: a failed start must not return a client", mode)
		}
	}
}

func TestMCPClose(t *testing.T) {
	c, _, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	c.Close()
	if !c.Exited() || time.Since(start) > 3*time.Second {
		t.Errorf("exited=%v after %v; the server should exit when its stdin closes", c.Exited(), time.Since(start))
	}
}

func TestMCPEnv(t *testing.T) {
	base := []string{"PATH=/bin", "LLM_API_KEY=sk-secret", "OPENAI_API_KEY=sk-other", "HOME=/home/u"}
	getenv := func(k string) (string, bool) {
		v, ok := map[string]string{"GH": "ghp_123"}[k]
		return v, ok
	}
	env, err := MCPEnv(MCPServerConfig{Env: map[string]string{"TOKEN": "${GH}", "MODE": "x-${GH}-y"}}, getenv, base)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(env, " ")
	if got != "PATH=/bin HOME=/home/u MODE=x-ghp_123-y TOKEN=ghp_123" {
		t.Errorf("env = %s", got)
	}
	if _, err := MCPEnv(MCPServerConfig{Env: map[string]string{"TOKEN": "${MISSING}"}}, getenv, base); err == nil ||
		!strings.Contains(err.Error(), "MISSING is not set") {
		t.Errorf("missing variable: err = %v", err)
	}

	// End to end: the server process really gets the configured token and not the API key.
	t.Setenv("LLM_API_KEY", "sk-secret")
	env, _ = MCPEnv(MCPServerConfig{Env: map[string]string{"TOKEN": "${GH}"}}, getenv, os.Environ())
	exe, _ := os.Executable()
	env = append(env, "FAKE_MCP_SERVER=1")
	c, err := StartMCP(context.Background(), "fake", t.TempDir(), exe, nil, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if out, _ := c.CallTool(context.Background(), "env", nil); out != "LLM_API_KEY= TOKEN=ghp_123" {
		t.Errorf("server environment: %q", out)
	}
}

func TestMCPTools(t *testing.T) {
	c, _, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	list, err := c.ListTools(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// All tools: prefixed names, dots cleaned, everything confirmed by default.
	taken := map[string]bool{"read_file": true}
	tools, info, warnings := MCPTools(c.Name, c, MCPServerConfig{}, list, taken)
	if len(tools) != 8 || len(warnings) != 0 {
		t.Fatalf("%d tools, warnings %v", len(tools), warnings)
	}
	byName := map[string]Tool{}
	for _, tl := range tools {
		byName[tl.Def.Name] = tl
		if !tl.NeedsConfirm {
			t.Errorf("%s: MCP tools must be confirmed unless auto-approved", tl.Def.Name)
		}
	}
	weird, ok := byName["mcp__fake__weird_name"]
	if !ok || info["mcp__fake__weird_name"] != (MCPToolInfo{Server: "fake", Tool: "weird.name"}) {
		t.Fatalf("weird.name not mapped: %v", info)
	}
	if out, err := weird.Run(context.Background(), json.RawMessage(`{}`)); out != "dot ok" || err != nil {
		t.Errorf("calling through the cleaned name: %q %v", out, err)
	}
	if d := byName["mcp__fake__echo"].Def; !strings.HasPrefix(d.Description.Value, "[MCP server fake] fake echo") {
		t.Errorf("description = %q", d.Description.Value)
	}
	if _, has := byName["mcp__fake__echo"].Def.Parameters["$schema"]; has {
		t.Error("$schema should be dropped from the parameters")
	}

	// Allow-list, auto-approve, a missing allow-listed tool, and a name collision.
	taken = map[string]bool{"mcp__fake__fail": true}
	tools, _, warnings = MCPTools(c.Name, c, MCPServerConfig{Tools: []string{"echo", "fail", "nope"}, AutoApprove: []string{"echo"}}, list, taken)
	if len(tools) != 1 || tools[0].Def.Name != "mcp__fake__echo" || tools[0].NeedsConfirm {
		t.Errorf("tools = %+v", tools)
	}
	all := strings.Join(warnings, "\n")
	if !strings.Contains(all, `"fail" skipped: its name mcp__fake__fail is already taken`) || !strings.Contains(all, `"nope" is listed`) {
		t.Errorf("warnings:\n%s", all)
	}
}

func TestMCPToolNameAndSchema(t *testing.T) {
	if n := mcpToolName("my server", strings.Repeat("x", 100)); len(n) != 64 || !strings.HasPrefix(n, "mcp__my_server__xxx") {
		t.Errorf("name = %q (%d)", n, len(n))
	}
	if s := mcpSchema(map[string]any{"properties": map[string]any{"a": 1}}); s["type"] != "object" || s["properties"] == nil {
		t.Errorf("missing type: %v", s)
	}
	if s := mcpSchema(map[string]any{"type": "string"}); s["type"] != "object" || len(s) != 2 {
		t.Errorf("non-object schema: %v", s)
	}
	if s := mcpSchema(nil); s["type"] != "object" {
		t.Errorf("nil schema: %v", s)
	}
}

func TestLoadMCPConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if cfg, err := LoadMCPConfig(path); err != nil || len(cfg.Servers) != 0 {
		t.Fatalf("missing file: %v %v", cfg, err)
	}
	os.WriteFile(path, []byte(`{"mcpServers":{"b":{"command":"x"},"a":{"command":"y","args":["1"],"auto_approve":["t"]}}}`), 0o644)
	cfg, err := LoadMCPConfig(path)
	if err != nil || strings.Join(cfg.Names(), ",") != "a,b" || cfg.Servers["a"].AutoApprove[0] != "t" {
		t.Errorf("cfg = %+v, err = %v", cfg, err)
	}
	os.WriteFile(path, []byte(`{"mcpServers":{"a":{}}}`), 0o644)
	if _, err := LoadMCPConfig(path); err == nil || !strings.Contains(err.Error(), `"a": has no command`) {
		t.Errorf("no command: %v", err)
	}
	for cfg, want := range map[string]string{
		`{"type":"http"}`:                                  "has no url",
		`{"type":"sse","url":"https://x/sse"}`:             "Streamable HTTP",
		`{"type":"ws","url":"https://x"}`:                  "unknown type",
		`{"command":"x","url":"https://x/mcp"}`:            "both command and url",
		`{"type":"stdio","url":"https://x/mcp"}`:           "has no command",
		`{"url":"https://x/mcp"}`:                          "",
		`{"type":"streamable-http","url":"https://x/mcp"}`: "",
	} {
		os.WriteFile(path, []byte(`{"mcpServers":{"a":`+cfg+`}}`), 0o644)
		c, err := LoadMCPConfig(path)
		switch {
		case want == "" && err != nil:
			t.Errorf("%s: %v", cfg, err)
		case want == "" && !c.Servers["a"].Remote():
			t.Errorf("%s should be remote", cfg)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: got %v, want %q", cfg, err, want)
		}
	}
	os.WriteFile(path, []byte(`{not json`), 0o644)
	if _, err := LoadMCPConfig(path); err == nil {
		t.Error("bad JSON must be an error")
	}
}
