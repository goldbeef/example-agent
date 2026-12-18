package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"
)

// MCP configuration and the bridge from MCP tools to agent Tools. See "MCP" in docs/implementation.md.

// MCPConfigFile is where the MCP servers are configured, relative to the workspace root.
const MCPConfigFile = ".agent/mcp.json"

// MCPServerConfig is one entry of "mcpServers" (the same shape Claude Desktop and Claude Code use).
// A local server has a command; a remote one has a url (see "Remote servers over HTTP").
type MCPServerConfig struct {
	Type        string            `json:"type"` // "stdio" (default with command) or "http" (default with url)
	Command     string            `json:"command"`
	Args        []string          `json:"args"`
	Env         map[string]string `json:"env"`
	URL         string            `json:"url"`
	Headers     map[string]string `json:"headers"`
	OAuth       *MCPOAuthConfig   `json:"oauth"`        // optional, for a remote server: a pre-registered app
	Tools       []string          `json:"tools"`        // optional: only offer these tools
	AutoApprove []string          `json:"auto_approve"` // optional: tools that run without asking
}

// MCPConfig is the content of .agent/mcp.json.
type MCPConfig struct {
	Servers map[string]MCPServerConfig `json:"mcpServers"`
}

// Names returns the server names, sorted, so startup output is stable.
func (c MCPConfig) Names() []string {
	var names []string
	for n := range c.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// LoadMCPConfig reads the config file. A missing file means no servers.
func LoadMCPConfig(path string) (MCPConfig, error) {
	var cfg MCPConfig
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	for name, s := range cfg.Servers {
		if err := s.check(); err != nil {
			return cfg, fmt.Errorf("%s: server %q: %w", path, name, err)
		}
	}
	return cfg, nil
}

// Remote reports whether the server is reached over HTTP rather than started as a process.
func (s MCPServerConfig) Remote() bool {
	return s.Type == "http" || s.Type == "streamable-http" || (s.Type == "" && s.URL != "")
}

func (s MCPServerConfig) check() error {
	switch s.Type {
	case "", "stdio", "http", "streamable-http":
	case "sse":
		return errors.New(`the old HTTP+SSE transport ("type": "sse") is not supported; use the server's Streamable HTTP endpoint ("type": "http"), often the same address ending in /mcp instead of /sse`)
	default:
		return fmt.Errorf("unknown type %q (use \"stdio\" or \"http\")", s.Type)
	}
	switch {
	case s.Command != "" && s.URL != "":
		return errors.New("has both command and url; a server is either started (command) or reached over HTTP (url)")
	case s.Remote() && s.URL == "":
		return errors.New("has no url")
	case !s.Remote() && s.Command == "":
		return errors.New("has no command")
	}
	return nil
}

// MCPRemote resolves a remote server's url, headers and oauth settings, with ${VAR} taken from getenv.
// A ${VAR} that is not set is an error, as in MCPEnv. The url must be https, or plain http to this machine.
func MCPRemote(s MCPServerConfig, getenv func(string) (string, bool)) (string, map[string]string, MCPOAuthConfig, error) {
	var oc MCPOAuthConfig
	url, err := expandVars(s.URL, getenv)
	if err != nil {
		return "", nil, oc, fmt.Errorf("url: %w", err)
	}
	if err := checkMCPURL(url); err != nil {
		return "", nil, oc, err
	}
	headers := map[string]string{}
	for k, v := range s.Headers {
		if headers[k], err = expandVars(v, getenv); err != nil {
			return "", nil, oc, fmt.Errorf("header %s: %w", k, err)
		}
	}
	if s.OAuth != nil {
		oc = *s.OAuth
		if oc.ClientSecret, err = expandVars(oc.ClientSecret, getenv); err != nil {
			return "", nil, oc, fmt.Errorf("oauth client_secret: %w", err)
		}
	}
	return url, headers, oc, nil
}

// expandVars replaces ${VAR} with its value from getenv; any VAR that is not set is an error.
func expandVars(s string, getenv func(string) (string, bool)) (string, error) {
	var missing []string
	out := envRef.ReplaceAllStringFunc(s, func(ref string) string {
		name := envRef.FindStringSubmatch(ref)[1]
		val, ok := getenv(name)
		if !ok {
			missing = append(missing, name)
		}
		return val
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("%s is not set", strings.Join(missing, ", "))
	}
	return out, nil
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// MCPEnv builds the server's environment: the agent's own environment without the API keys
// (like run_command), plus the configured variables with ${VAR} taken from the agent's environment.
// A ${VAR} that is not set is an error, so a server never starts with an empty token by accident.
func MCPEnv(s MCPServerConfig, getenv func(string) (string, bool), base []string) ([]string, error) {
	env := cleanEnv(base)
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, err := expandVars(s.Env[k], getenv)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		env = append(env, k+"="+v)
	}
	return env, nil
}

// MCPToolInfo says where an agent tool comes from, for the confirmation prompt.
type MCPToolInfo struct {
	Server, Tool string
}

var unsafeNameChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// mcpToolName builds the agent-side name: mcp__<server>__<tool>, limited to what Chat Completions
// accepts for function names ([a-zA-Z0-9_-], at most 64 characters).
func mcpToolName(server, tool string) string {
	name := "mcp__" + unsafeNameChars.ReplaceAllString(server, "_") + "__" + unsafeNameChars.ReplaceAllString(tool, "_")
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}

// MCPTools turns the tools of the server named server into agent Tools, applying the config's tools
// allow-list and auto_approve; calls go to c (an *MCPServer, which restarts the server if it exited).
// taken holds names already in use (built-in tools and other servers); new names are added.
// It returns the tools, where each came from, and warnings.
func MCPTools(server string, c MCPCaller, s MCPServerConfig, list []MCPTool, taken map[string]bool) ([]Tool, map[string]MCPToolInfo, []string) {
	only := map[string]bool{}
	for _, t := range s.Tools {
		only[t] = true
	}
	auto := map[string]bool{}
	for _, t := range s.AutoApprove {
		auto[t] = true
	}
	var tools []Tool
	info := map[string]MCPToolInfo{}
	var warnings []string
	found := map[string]bool{}
	for _, t := range list {
		found[t.Name] = true
		if len(only) > 0 && !only[t.Name] {
			continue
		}
		name := mcpToolName(server, t.Name)
		if taken[name] {
			warnings = append(warnings, fmt.Sprintf("tool %q skipped: its name %s is already taken", t.Name, name))
			continue
		}
		taken[name] = true
		info[name] = MCPToolInfo{Server: server, Tool: t.Name}
		remote := t.Name
		tools = append(tools, Tool{
			Def: tool(name, truncate("[MCP server "+server+"] "+t.Description, 1024), mcpSchema(t.InputSchema)),
			Run: func(ctx context.Context, input json.RawMessage) (string, error) {
				return c.CallTool(ctx, remote, input)
			},
			NeedsConfirm: !auto[t.Name],
		})
	}
	for _, t := range s.Tools {
		if !found[t] {
			warnings = append(warnings, fmt.Sprintf("tool %q is listed in \"tools\" but the server has no such tool", t))
		}
	}
	return tools, info, warnings
}

// mcpSchema adapts an MCP inputSchema for Chat Completions: it must be an object schema;
// "$schema" is dropped because some providers reject unknown top-level keywords.
func mcpSchema(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		if k != "$schema" {
			out[k] = v
		}
	}
	switch out["type"] {
	case "object":
	case nil:
		out["type"] = "object"
	default: // not an object schema: offer a tool without parameters rather than an invalid one
		out = map[string]any{"type": "object"}
	}
	if _, ok := out["properties"]; !ok {
		out["properties"] = map[string]any{}
	}
	return out
}
