package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example-agent/agent"
)

// mcpDocsServer is a minimal MCP server over HTTP (JSON answers) with resources and prompts.
func mcpDocsServer(t *testing.T) *mcpServer {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				URI       string            `json:"uri"`
				Name      string            `json:"name"`
				Arguments map[string]string `json:"arguments"`
			} `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&msg)
		if len(msg.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
		switch msg.Method {
		case "initialize":
			reply["result"] = map[string]any{"protocolVersion": "2025-11-25", "serverInfo": map[string]any{"name": "docs"},
				"capabilities": map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "prompts": map[string]any{}}}
		case "resources/read":
			if msg.Params.URI == "file:///guide.md" {
				reply["result"] = map[string]any{"contents": []any{map[string]any{"uri": msg.Params.URI, "text": "Deploy with make ship."}}}
			} else {
				reply["error"] = map[string]any{"code": -32002, "message": "Resource not found"}
			}
		case "prompts/get":
			text := "Review " + msg.Params.Arguments["file"] + " for " + msg.Params.Arguments["focus"]
			reply["result"] = map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": text}}}}
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "Method not found"}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(reply)
	})
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	c, err := agent.ConnectMCP(context.Background(), "docs", ts.URL+"/mcp", nil, nil, agent.MCPOAuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	srv := &mcpServer{name: "docs", client: c, server: agent.NewMCPServer(c, nil),
		resources: []agent.MCPResource{{URI: "file:///guide.md", Name: "guide"}, {URI: "file:///api.md", Title: "API reference"}},
		prompts: []agent.MCPPrompt{
			{Name: "review", Description: "Review a file", Arguments: []agent.MCPPromptArgument{{Name: "file", Required: true}, {Name: "focus"}}},
			{Name: "hello"},
		}}
	t.Cleanup(srv.server.Close)
	return srv
}

func docsCommands(t *testing.T, out *strings.Builder) *commands {
	c := testCommands(out)
	c.mcp.servers = []mcpServer{*mcpDocsServer(t)}
	return c
}

func TestPromptCommands(t *testing.T) {
	var out strings.Builder
	c := docsCommands(t, &out)
	if name, args, ok := parseSlash("/docs:review main.go error handling"); !ok || name != "docs:review" || args != "main.go error handling" {
		t.Errorf("parseSlash: %q %q %v", name, args, ok)
	}
	if got := texts(comp(c, "/docs")); got != "/docs:hello /docs:review" {
		t.Errorf("menu: %s", got)
	}
	if items := comp(c, "/docs:r"); len(items) != 1 || !strings.Contains(items[0].Description, "prompt: Review a file  <file> [focus]") {
		t.Errorf("menu entry: %+v", items)
	}
	task, quit := c.handle("docs:review", "main.go error handling")
	if quit || task != "Review main.go for error handling" || !strings.Contains(out.String(), "📝 prompt review from docs:\n    Review main.go") {
		t.Errorf("task %q, output:\n%s", task, out.String())
	}
	out.Reset()
	if task, _ := c.handle("docs:review", ""); task != "" || !strings.Contains(out.String(), "prompt review needs file\nUsage: /docs:review <file> [focus]") {
		t.Errorf("missing argument: %q\n%s", task, out.String())
	}
	out.Reset()
	if task, _ := c.handle("docs:nope", ""); task != "" || !strings.Contains(out.String(), "Unknown command /docs:nope") {
		t.Errorf("unknown prompt: %s", out.String())
	}
	out.Reset()
	c.handle("help", "")
	if !strings.Contains(out.String(), "/docs:review") || !strings.Contains(out.String(), "@<server>:<uri>") {
		t.Errorf("/help should list prompts and mention @:\n%s", out.String())
	}
}

func TestParsePromptArgs(t *testing.T) {
	p := agent.MCPPrompt{Name: "review", Arguments: []agent.MCPPromptArgument{{Name: "file", Required: true}, {Name: "focus"}}}
	for line, want := range map[string]string{
		"main.go":                          "file=main.go focus=",
		"main.go error handling":           "file=main.go focus=error handling",
		`"my file.go" speed`:               "file=my file.go focus=speed",
		`focus="error handling" file=a.go`: "file=a.go focus=error handling",
		"file=a.go":                        "file=a.go focus=",
		"x=1 y":                            "file=x=1 focus=y", // not all known names: positional
	} {
		v, err := parsePromptArgs(p, line)
		if got := "file=" + v["file"] + " focus=" + v["focus"]; err != nil || got != want {
			t.Errorf("%q → %q %v, want %q", line, got, err, want)
		}
	}
	if _, err := parsePromptArgs(p, ""); err == nil {
		t.Error("missing required argument")
	}
	if _, err := parsePromptArgs(agent.MCPPrompt{Name: "hello"}, "extra"); err == nil {
		t.Error("a prompt without arguments takes none")
	}
}

func TestMentions(t *testing.T) {
	var out strings.Builder
	c := docsCommands(t, &out)
	got, err := c.expandMentions("how do I deploy? see @docs:file:///guide.md.")
	if err != nil || !strings.HasPrefix(got, "how do I deploy? see @docs:file:///guide.md.\n\n<attached resource=\"docs:file:///guide.md\">\nDeploy with make ship.\n</attached>") {
		t.Errorf("got %q %v", got, err)
	}
	if !strings.Contains(out.String(), "📎 attached docs:file:///guide.md") {
		t.Errorf("output: %s", out.String())
	}
	for _, in := range []string{"mail me at a@docs.example", "ping @everyone", "@other:file:///x", "no mentions"} {
		if got, err := c.expandMentions(in); err != nil || got != in {
			t.Errorf("%q should be left alone: %q %v", in, got, err)
		}
	}
	if _, err := c.expandMentions("read @docs:file:///missing.md"); err == nil || !strings.Contains(err.Error(), "cannot attach @docs:file:///missing.md") {
		t.Errorf("unreadable reference: %v", err)
	}

	items, start := c.complete("explain @docs:file:///g")
	if texts(items) != "@docs:file:///guide.md" || start != len("explain ") || items[0].Description != "guide" {
		t.Errorf("mention completion: %+v at %d", items, start)
	}
	if items, _ := c.complete("@"); texts(items) != "@docs:file:///guide.md @docs:file:///api.md" || items[1].Description != "API reference" {
		t.Errorf("all resources: %+v", items)
	}
	if items, start := c.complete("你好 @d"); len(items) != 2 || start != 3 {
		t.Errorf("start must count runes: %d %+v", start, items)
	}
}
