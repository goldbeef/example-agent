package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// MCP resources (data a server lets the client read) and prompts (request templates for the user).
// See "Resources and prompts" in docs/implementation.md.

// maxResourceBytes is the most resource text given to the model per read, like read_file.
const maxResourceBytes = maxReadBytes

// MCPResource is one resource a server lists.
type MCPResource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType"`
	Size        int64  `json:"size"`
}

// MCPResourceTemplate is a parameterized resource URI (RFC 6570), e.g. file:///logs/{date}.
type MCPResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType"`
}

// MCPPrompt is one prompt a server offers.
type MCPPrompt struct {
	Name        string              `json:"name"`
	Title       string              `json:"title"`
	Description string              `json:"description"`
	Arguments   []MCPPromptArgument `json:"arguments"`
}

// MCPPromptArgument is one argument of a prompt.
type MCPPromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// Usage is the prompt's argument line: <required> [optional].
func (p MCPPrompt) Usage() string {
	var parts []string
	for _, a := range p.Arguments {
		if a.Required {
			parts = append(parts, "<"+a.Name+">")
		} else {
			parts = append(parts, "["+a.Name+"]")
		}
	}
	return strings.Join(parts, " ")
}

// Has reports whether the server declared a capability (tools, resources, prompts, …).
func (c *MCPClient) Has(capability string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.Capabilities, capability)
}

// listPaged reads every page of a list method (tools/list, resources/list, …); field is the result's array.
func listPaged[T any](ctx context.Context, c *MCPClient, method, field string) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpStartTimeout)
	defer cancel()
	var all []T
	cursor := ""
	for page := 0; page < 100; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.call(ctx, method, params)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		var res map[string]json.RawMessage
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("%s: bad result: %w", method, err)
		}
		var items []T
		if len(res[field]) > 0 {
			if err := json.Unmarshal(res[field], &items); err != nil {
				return nil, fmt.Errorf("%s: bad result: %w", method, err)
			}
		}
		all = append(all, items...)
		var next string
		_ = json.Unmarshal(res["nextCursor"], &next)
		if next == "" {
			return all, nil
		}
		cursor = next
	}
	return nil, fmt.Errorf("%s: too many pages", method)
}

// ListResources returns the server's resources (none if it has no resources capability).
func (c *MCPClient) ListResources(ctx context.Context) ([]MCPResource, error) {
	if !c.Has("resources") {
		return nil, nil
	}
	return listPaged[MCPResource](ctx, c, "resources/list", "resources")
}

// ListResourceTemplates returns the server's resource templates. A server that doesn't implement
// templates (method not found) has none.
func (c *MCPClient) ListResourceTemplates(ctx context.Context) ([]MCPResourceTemplate, error) {
	if !c.Has("resources") {
		return nil, nil
	}
	t, err := listPaged[MCPResourceTemplate](ctx, c, "resources/templates/list", "resourceTemplates")
	var re *rpcError
	if errors.As(err, &re) && re.Code == -32601 {
		return nil, nil
	}
	return t, err
}

// ReadResource reads one resource and turns it into text for the model.
func (c *MCPClient) ReadResource(ctx context.Context, uri string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()
	raw, err := c.call(ctx, "resources/read", map[string]any{"uri": uri})
	if err != nil {
		return "", err
	}
	var res struct {
		Contents []struct {
			URI      string  `json:"uri"`
			MimeType string  `json:"mimeType"`
			Text     *string `json:"text"`
			Blob     string  `json:"blob"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("bad resources/read result: %w", err)
	}
	var parts []string
	for _, item := range res.Contents {
		var text string
		if item.Text != nil {
			text = *item.Text
		} else {
			size := base64.StdEncoding.DecodedLen(len(item.Blob))
			text = fmt.Sprintf("[binary content omitted: %s, %s]", orDefault(item.MimeType, "unknown type"), byteSize(size))
		}
		if len(res.Contents) > 1 {
			text = fmt.Sprintf("--- %s (%s)\n%s", item.URI, orDefault(item.MimeType, "text"), text)
		}
		parts = append(parts, text)
	}
	if len(parts) == 0 {
		return "(empty resource)", nil
	}
	return limitText(strings.Join(parts, "\n"), maxResourceBytes), nil
}

// ListPrompts returns the server's prompts (none if it has no prompts capability).
func (c *MCPClient) ListPrompts(ctx context.Context) ([]MCPPrompt, error) {
	if !c.Has("prompts") {
		return nil, nil
	}
	return listPaged[MCPPrompt](ctx, c, "prompts/list", "prompts")
}

// GetPrompt fills a prompt in and returns it as one message: the text of a single user message, or
// all messages with role labels.
func (c *MCPClient) GetPrompt(ctx context.Context, name string, args map[string]string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()
	params := map[string]any{"name": name}
	if len(args) > 0 {
		params["arguments"] = args
	}
	raw, err := c.call(ctx, "prompts/get", params)
	if err != nil {
		return "", err
	}
	var res struct {
		Messages []struct {
			Role    string     `json:"role"`
			Content mcpContent `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("bad prompts/get result: %w", err)
	}
	if len(res.Messages) == 0 {
		return "", fmt.Errorf("prompt %s returned no messages", name)
	}
	if len(res.Messages) == 1 && res.Messages[0].Role == "user" {
		return limitText(res.Messages[0].Content.text(), maxResourceBytes), nil
	}
	var parts []string
	for _, m := range res.Messages {
		parts = append(parts, fmt.Sprintf("[%s]\n%s", m.Role, m.Content.text()))
	}
	return limitText(strings.Join(parts, "\n\n"), maxResourceBytes), nil
}

// MCPResourceSource is what the resource tools need from one started server (an *MCPServer).
type MCPResourceSource interface {
	ListResources(ctx context.Context) ([]MCPResource, error)
	ListResourceTemplates(ctx context.Context) ([]MCPResourceTemplate, error)
	ReadResource(ctx context.Context, uri string) (string, error)
}

// MCPResourceTools returns mcp_list_resources and mcp_read_resource for the servers that have
// resources (keyed by server name), or nothing when there are none.
func MCPResourceTools(servers map[string]MCPResourceSource) []Tool {
	if len(servers) == 0 {
		return nil
	}
	names := make([]string, 0, len(servers))
	for n := range servers {
		names = append(names, n)
	}
	sort.Strings(names)
	serverParam := map[string]any{"type": "string", "description": "MCP server name: " + strings.Join(names, ", "), "enum": names}

	list := Tool{
		Def: tool("mcp_list_resources",
			"List the resources (data addressed by a URI: files, schemas, documents, …) and URI templates that MCP servers offer. Read one with mcp_read_resource.",
			map[string]any{"type": "object", "properties": map[string]any{"server": serverParam}}),
		Run: func(ctx context.Context, input json.RawMessage) (string, error) {
			in, err := decode[struct{ Server string }](input)
			if err != nil {
				return "", err
			}
			only := names
			if in.Server != "" {
				if servers[in.Server] == nil {
					return "", fmt.Errorf("no MCP server %q with resources (have: %s)", in.Server, strings.Join(names, ", "))
				}
				only = []string{in.Server}
			}
			var b strings.Builder
			for _, n := range only {
				res, err := servers[n].ListResources(ctx)
				if err != nil {
					fmt.Fprintf(&b, "%s: error: %v\n", n, err)
					continue
				}
				tmpl, err := servers[n].ListResourceTemplates(ctx)
				if err != nil {
					fmt.Fprintf(&b, "%s: error listing templates: %v\n", n, err)
				}
				fmt.Fprintf(&b, "%s: %d resources, %d templates\n", n, len(res), len(tmpl))
				for i, r := range res {
					if i == 200 {
						fmt.Fprintf(&b, "  … %d more\n", len(res)-200)
						break
					}
					fmt.Fprintf(&b, "  %s%s\n", r.URI, describeResource(r.Name, r.Title, r.Description, r.MimeType))
				}
				for _, t := range tmpl {
					fmt.Fprintf(&b, "  template %s%s\n", t.URITemplate, describeResource(t.Name, t.Title, t.Description, t.MimeType))
				}
			}
			return b.String(), nil
		},
	}
	read := Tool{
		Def: tool("mcp_read_resource",
			"Read one resource of an MCP server by its URI (from mcp_list_resources, or a URI template filled in). Returns its text; binary content is omitted.",
			map[string]any{"type": "object", "properties": map[string]any{
				"server": serverParam,
				"uri":    str("The resource URI"),
			}, "required": []string{"server", "uri"}}),
		Run: func(ctx context.Context, input json.RawMessage) (string, error) {
			in, err := decode[struct{ Server, URI string }](input)
			if err != nil {
				return "", err
			}
			src := servers[in.Server]
			if src == nil {
				return "", fmt.Errorf("no MCP server %q with resources (have: %s)", in.Server, strings.Join(names, ", "))
			}
			if in.URI == "" {
				return "", errors.New("uri is required")
			}
			return src.ReadResource(ctx, in.URI)
		},
	}
	return []Tool{list, read}
}

func describeResource(name, title, desc, mime string) string {
	var parts []string
	if title != "" {
		parts = append(parts, title)
	} else if name != "" {
		parts = append(parts, name)
	}
	if mime != "" {
		parts = append(parts, "("+mime+")")
	}
	out := strings.Join(parts, " ")
	if desc != "" {
		out += ": " + truncate(strings.Join(strings.Fields(desc), " "), 200)
	}
	if out == "" {
		return ""
	}
	return " — " + out
}

// limitText cuts text to max bytes (on a rune boundary), saying so.
func limitText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n… (cut: %s of %s shown)", byteSize(cut), byteSize(len(s)))
}

func byteSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
