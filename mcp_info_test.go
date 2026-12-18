package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"example-agent/agent"
)

func TestParamSummary(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"zeta":  map[string]any{"type": "integer"},
			"query": map[string]any{"type": "string"},
			"time":  map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}},
			"mode":  map[string]any{"type": "string", "enum": []any{"fast", "slow"}},
			"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"limit": map[string]any{"type": []any{"integer", "null"}},
			"x":     map[string]any{},
		},
		"required": []any{"query", "mode", "missing"},
	}
	want := "query string (required), mode one of fast/slow (required), limit integer|null, tags array of string, time string|null, x any, zeta integer"
	if got := paramSummary(schema); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := paramSummary(map[string]any{"type": "object"}); got != "(no parameters)" {
		t.Errorf("no parameters: %s", got)
	}
}

func TestPrintMCPServer(t *testing.T) {
	yes, no := true, false
	client := &agent.MCPClient{Name: "prom", ServerName: "Prometheus MCP", ServerVersion: "3.2.0", Protocol: "2025-06-18",
		Capabilities: []string{"logging", "tools"}, Instructions: "Use   PromQL.\nBe brief."}
	srv := mcpServer{
		name:   "prom",
		client: client,
		config: agent.MCPServerConfig{Command: "docker", Args: []string{"run", "-i", "img"},
			Tools: []string{"execute_query", "get_targets", "nope"}, AutoApprove: []string{"get_targets"}},
		tools: []agent.MCPTool{
			{Name: "execute_query", Description: "Execute a PromQL query\nMore details.",
				InputSchema: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}, "required": []any{"query"}},
				Annotations: &agent.MCPToolAnnotations{ReadOnlyHint: &yes, DestructiveHint: &no}},
			{Name: "get_targets", Description: "Get scrape targets", InputSchema: map[string]any{"type": "object"}},
			{Name: "list_metrics", Description: "List metrics"},
		},
	}
	var out strings.Builder
	printMCPServer(&out, srv, map[string]bool{"read_file": true})
	got := out.String()
	for _, want := range []string{
		"prom: Prometheus MCP 3.2.0 · protocol 2025-06-18\n",
		"  command:       docker run -i img\n",
		"  capabilities:  logging, tools (not used: logging)\n",
		"  instructions:  Use PromQL. Be brief.\n",
		"  tools (2 of 3 offered to the model):\n",
		"    execute_query → mcp__prom__execute_query   server hints: read-only · asks first\n        Execute a PromQL query\n        query string (required)\n",
		"    get_targets → mcp__prom__get_targets   auto-approved\n        Get scrape targets\n        (no parameters)\n",
		"    list_metrics   (not offered)\n",
		`  ⚠️  tool "nope" is listed in "tools" but the server has no such tool`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q\n--- output ---\n%s", want, got)
		}
	}

	out.Reset()
	printMCPServer(&out, mcpServer{name: "bad", config: agent.MCPServerConfig{Command: "nope"}, err: errors.New("exec: not found")}, nil)
	if out.String() != "bad: failed: exec: not found\n  command:       nope\n" {
		t.Errorf("failed server: %q", out.String())
	}
}

func TestServerAction(t *testing.T) {
	local := agent.MCPServerConfig{Command: "npx", Args: []string{"-y", "srv"}}
	if got := serverAction(local); got != "run npx -y srv" {
		t.Errorf("local: %q", got)
	}
	remote := agent.MCPServerConfig{Type: "http", URL: "https://mcp.example.com/mcp",
		Headers: map[string]string{"X-Key": "${KEY}", "Authorization": "Bearer secret-value"}}
	got := serverAction(remote)
	if got != "connect to https://mcp.example.com/mcp (sending headers Authorization, X-Key)" {
		t.Errorf("remote: %q", got)
	}
	if strings.Contains(got, "secret") || whereLabel(remote) != "url:" || whereLabel(local) != "command:" {
		t.Errorf("header values must never be shown: %q", got)
	}
}

func TestPrintResourcesAndPrompts(t *testing.T) {
	srv := mcpServer{name: "docs",
		templates: []agent.MCPResourceTemplate{{URITemplate: "file:///logs/{date}", Name: "logs"}},
		prompts:   []agent.MCPPrompt{{Name: "review", Description: "Review a file\nin detail", Arguments: []agent.MCPPromptArgument{{Name: "file", Required: true}}}}}
	for i := 0; i < 12; i++ {
		srv.resources = append(srv.resources, agent.MCPResource{URI: fmt.Sprintf("file:///%d.md", i), Name: "doc", MimeType: "text/markdown"})
	}
	var b strings.Builder
	printResources(&b, srv)
	printPrompts(&b, srv)
	for _, want := range []string{
		"  resources (12, 1 templates; attach with @docs:<uri>):\n    file:///0.md   (doc, text/markdown)\n",
		"    … 2 more (the model lists them all with mcp_list_resources)\n    template file:///logs/{date}   (logs)\n",
		"  prompts (1; run with /docs:<prompt>):\n    /docs:review <file>\n        Review a file\n",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("lacks %q:\n%s", want, b.String())
		}
	}
	var empty strings.Builder
	printResources(&empty, mcpServer{name: "x"})
	printPrompts(&empty, mcpServer{name: "x"})
	if empty.Len() != 0 {
		t.Errorf("nothing to show: %q", empty.String())
	}
}
