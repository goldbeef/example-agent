package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"example-agent/agent"
)

// -mcp: start the configured MCP servers the same way a normal run does, print what they offer
// (server metadata and tools, as the model would get them) and exit. No model call.
// See "Inspecting servers" in docs/implementation.md.

// runMCPInfo returns the exit status: 1 if the config is broken or a server failed.
func runMCPInfo(root string, taken map[string]bool, readLine func(prompt string) (string, error)) int {
	servers, status, close, err := launchMCP(root, readLine)
	defer close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if status != "" {
		fmt.Println("MCP:", status)
		return 0
	}
	code := 0
	for _, srv := range servers {
		fmt.Println()
		printMCPServer(os.Stdout, srv, taken)
		if srv.err != nil {
			code = 1
		}
	}
	return code
}

// printMCPServer describes one server and its tools.
func printMCPServer(w io.Writer, srv mcpServer, taken map[string]bool) {
	if srv.err != nil {
		fmt.Fprintf(w, "%s: failed: %v\n  %-14s %s\n", srv.name, srv.err, whereLabel(srv.config), commandLine(srv.config))
		return
	}
	c := srv.client
	status := ""
	if srv.server != nil {
		c = srv.server.Client() // the latest process, if it was restarted
		status = srv.server.Status()
	}
	fmt.Fprintf(w, "%s: %s %s · protocol %s\n", srv.name, c.ServerName, c.ServerVersion, c.Protocol)
	if status != "" {
		fmt.Fprintf(w, "  status:        %s\n", status)
	}
	fmt.Fprintf(w, "  %-14s %s\n", whereLabel(srv.config), commandLine(srv.config))
	if auth := c.AuthStatus(); auth != "" {
		fmt.Fprintf(w, "  auth:          %s\n", auth)
	}
	caps := strings.Join(c.Capabilities, ", ")
	var unused []string
	for _, k := range c.Capabilities {
		if k != "tools" && k != "resources" && k != "prompts" {
			unused = append(unused, k)
		}
	}
	if len(unused) > 0 {
		caps += " (not used: " + strings.Join(unused, ", ") + ")"
	}
	fmt.Fprintf(w, "  capabilities:  %s\n", caps)
	if c.Instructions != "" {
		fmt.Fprintf(w, "  instructions:  %s\n", truncate(strings.Join(strings.Fields(c.Instructions), " "), 300))
	}

	// Run the same conversion a normal start does, so names, filtering and confirmation match.
	names := map[string]bool{}
	for k := range taken {
		names[k] = true
	}
	tools, info, warnings := agent.MCPTools(srv.name, c, srv.config, srv.tools, names)
	offered := map[string]agent.Tool{} // server tool name → agent tool
	for _, t := range tools {
		offered[info[t.Def.Name].Tool] = t
	}
	fmt.Fprintf(w, "  tools (%d of %d offered to the model):\n", len(tools), len(srv.tools))
	for _, t := range srv.tools {
		at, ok := offered[t.Name]
		if !ok {
			fmt.Fprintf(w, "    %s   (not offered)\n", t.Name)
			continue
		}
		status := "asks first"
		if !at.NeedsConfirm {
			status = "auto-approved"
		}
		if hints := toolHints(t.Annotations); hints != "" {
			status = "server hints: " + hints + " · " + status
		}
		fmt.Fprintf(w, "    %s → %s   %s\n", t.Name, at.Def.Name, status)
		if d := firstLine(t.Description); d != "" {
			fmt.Fprintf(w, "        %s\n", truncate(d, 110))
		}
		fmt.Fprintf(w, "        %s\n", paramSummary(t.InputSchema))
	}
	printResources(w, srv)
	printPrompts(w, srv)
	for _, warn := range append(warnings, srv.listErrs...) {
		fmt.Fprintf(w, "  ⚠️  %s\n", warn)
	}
}

// printResources lists the first resources and all templates; the model reads them with
// mcp_read_resource, the user attaches them with @<server>:<uri>.
func printResources(w io.Writer, srv mcpServer) {
	if len(srv.resources)+len(srv.templates) == 0 {
		return
	}
	fmt.Fprintf(w, "  resources (%d, %d templates; attach with @%s:<uri>):\n", len(srv.resources), len(srv.templates), srv.name)
	const shown = 10
	for i, r := range srv.resources {
		if i == shown {
			fmt.Fprintf(w, "    … %d more (the model lists them all with mcp_list_resources)\n", len(srv.resources)-shown)
			break
		}
		fmt.Fprintf(w, "    %s%s\n", r.URI, resourceNote(r.Title, r.Name, r.MimeType))
	}
	for _, t := range srv.templates {
		fmt.Fprintf(w, "    template %s%s\n", t.URITemplate, resourceNote(t.Title, t.Name, t.MimeType))
	}
}

func resourceNote(title, name, mime string) string {
	parts := []string{}
	if n := orText(title, name); n != "" {
		parts = append(parts, n)
	}
	if mime != "" {
		parts = append(parts, mime)
	}
	if len(parts) == 0 {
		return ""
	}
	return "   (" + strings.Join(parts, ", ") + ")"
}

// printPrompts lists the prompts as the slash commands that run them.
func printPrompts(w io.Writer, srv mcpServer) {
	if len(srv.prompts) == 0 {
		return
	}
	fmt.Fprintf(w, "  prompts (%d; run with /%s:<prompt>):\n", len(srv.prompts), srv.name)
	for _, p := range srv.prompts {
		line := "/" + srv.name + ":" + p.Name
		if u := p.Usage(); u != "" {
			line += " " + u
		}
		fmt.Fprintf(w, "    %s\n", line)
		if d := firstLine(orText(p.Description, p.Title)); d != "" {
			fmt.Fprintf(w, "        %s\n", truncate(d, 110))
		}
	}
}

// toolHints renders the annotations a server set to true.
func toolHints(a *agent.MCPToolAnnotations) string {
	if a == nil {
		return ""
	}
	var out []string
	for _, h := range []struct {
		v    *bool
		name string
	}{{a.ReadOnlyHint, "read-only"}, {a.DestructiveHint, "destructive"}, {a.IdempotentHint, "idempotent"}, {a.OpenWorldHint, "open-world"}} {
		if h.v != nil && *h.v {
			out = append(out, h.name)
		}
	}
	return strings.Join(out, ", ")
}

// paramSummary lists a tool's parameters from its JSON Schema: required ones first (in the
// schema's order), then the others by name.
func paramSummary(schema map[string]any) string {
	props, _ := schema["properties"].(map[string]any)
	if len(props) == 0 {
		return "(no parameters)"
	}
	required := map[string]bool{}
	var order []string
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if name, ok := r.(string); ok && props[name] != nil && !required[name] {
				required[name] = true
				order = append(order, name)
			}
		}
	}
	var rest []string
	for name := range props {
		if !required[name] {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	var parts []string
	for _, name := range append(order, rest...) {
		p := name + " " + schemaType(props[name])
		if required[name] {
			p += " (required)"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

// schemaType gives a short type for one property: string, integer|null, array of string, one of a/b …
func schemaType(v any) string {
	p, _ := v.(map[string]any)
	if p == nil {
		return "any"
	}
	if enum, ok := p["enum"].([]any); ok && len(enum) > 0 {
		var vals []string
		for _, e := range enum {
			vals = append(vals, fmt.Sprint(e))
		}
		return "one of " + strings.Join(vals, "/")
	}
	switch t := p["type"].(type) {
	case string:
		if t == "array" {
			return "array of " + schemaType(p["items"])
		}
		return t
	case []any:
		var types []string
		for _, x := range t {
			types = append(types, fmt.Sprint(x))
		}
		return strings.Join(types, "|")
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if alts, ok := p[key].([]any); ok {
			var types []string
			for _, alt := range alts {
				types = append(types, schemaType(alt))
			}
			return strings.Join(types, "|")
		}
	}
	return "any"
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// whereLabel names the line that says where the server is: its command, or its URL.
func whereLabel(s agent.MCPServerConfig) string {
	if s.Remote() {
		return "url:"
	}
	return "command:"
}
