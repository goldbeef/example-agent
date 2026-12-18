package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPResources(t *testing.T) {
	c, _, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	res, err := c.ListResources(ctx)
	if err != nil || len(res) != 3 || res[1].URI != "db://shop/orders/schema" {
		t.Fatalf("resources (two pages): %+v %v", res, err)
	}
	tmpl, err := c.ListResourceTemplates(ctx)
	if err != nil || len(tmpl) != 1 || tmpl[0].URITemplate != "file:///logs/{date}" {
		t.Fatalf("templates: %+v %v", tmpl, err)
	}
	for uri, want := range map[string]string{
		"file:///readme.md":       "# Readme",
		"file:///logo.png":        "[binary content omitted: image/png, 3 KB]",
		"file:///logs/2026-12-18": "--- file:///logs/2026-12-18 (text)\nlog a\n--- file:///logs/2026-12-18#2 (text)\nlog b",
	} {
		if got, err := c.ReadResource(ctx, uri); err != nil || got != want {
			t.Errorf("read %s = %q, %v; want %q", uri, got, err, want)
		}
	}
	big, err := c.ReadResource(ctx, "file:///big")
	if err != nil || len(big) > maxResourceBytes+100 || !strings.Contains(big, "(cut: 100 KB of 200 KB shown)") {
		t.Errorf("big resource: %d bytes, %v, tail %q", len(big), err, big[len(big)-40:])
	}
	if _, err := c.ReadResource(ctx, "file:///missing"); err == nil || !strings.Contains(err.Error(), "Resource not found") {
		t.Errorf("missing resource: %v", err)
	}
}

func TestMCPPrompts(t *testing.T) {
	c, _, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	prompts, err := c.ListPrompts(ctx)
	if err != nil || len(prompts) != 2 || prompts[0].Usage() != "<file> [focus]" || prompts[1].Usage() != "" {
		t.Fatalf("prompts: %+v %v", prompts, err)
	}
	got, err := c.GetPrompt(ctx, "review", map[string]string{"file": "main.go"})
	if err != nil || got != "Review main.go, focusing on everything" {
		t.Errorf("review: %q %v", got, err)
	}
	got, err = c.GetPrompt(ctx, "chat", nil)
	if err != nil || got != "[user]\nHi\n\n[assistant]\nHello\n\n[user]\n[image omitted (image/png)]" {
		t.Errorf("chat: %q %v", got, err)
	}
	if _, err := c.GetPrompt(ctx, "nope", nil); err == nil {
		t.Error("unknown prompt should fail")
	}
}

func TestMCPNoResourcesCapability(t *testing.T) {
	empty := &MCPClient{} // declared nothing: no resources or prompts calls are made
	if r, err := empty.ListResources(context.Background()); r != nil || err != nil {
		t.Errorf("no capability, no call: %v %v", r, err)
	}
	if p, err := empty.ListPrompts(context.Background()); p != nil || err != nil {
		t.Errorf("no capability, no call: %v %v", p, err)
	}
}

func TestMCPResourceTools(t *testing.T) {
	if MCPResourceTools(nil) != nil {
		t.Error("no servers with resources: no tools")
	}
	c, _, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewMCPServer(c, nil)
	defer srv.Close()
	tools := MCPResourceTools(map[string]MCPResourceSource{"docs": srv})
	if len(tools) != 2 || tools[0].Def.Name != "mcp_list_resources" || tools[1].Def.Name != "mcp_read_resource" || tools[0].NeedsConfirm || tools[1].NeedsConfirm {
		t.Fatalf("tools: %+v", tools)
	}
	ctx := context.Background()
	out, err := tools[0].Run(ctx, json.RawMessage(`{}`))
	for _, want := range []string{"docs: 3 resources, 1 templates", "file:///readme.md — readme (text/markdown)",
		"db://shop/orders/schema — orders schema: Columns of the orders table", "template file:///logs/{date} — logs"} {
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s %v", want, out, err)
		}
	}
	if out, err := tools[1].Run(ctx, json.RawMessage(`{"server":"docs","uri":"db://shop/orders/schema"}`)); err != nil || out != "id bigint, total_cents int" {
		t.Errorf("read: %q %v", out, err)
	}
	if _, err := tools[1].Run(ctx, json.RawMessage(`{"server":"other","uri":"x"}`)); err == nil || !strings.Contains(err.Error(), `no MCP server "other"`) {
		t.Errorf("unknown server: %v", err)
	}
	if _, err := tools[0].Run(ctx, json.RawMessage(`{"server":"other"}`)); err == nil {
		t.Error("listing an unknown server should fail")
	}
}
