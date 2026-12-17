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
type MCPServerConfig struct {
	Command     string            `json:"command"`
	Args        []string          `json:"args"`
	Env         map[string]string `json:"env"`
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
		if s.Command == "" {
			return cfg, fmt.Errorf("%s: server %q has no command", path, name)
		}
	}
	return cfg, nil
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
		var missing []string
		v := envRef.ReplaceAllStringFunc(s.Env[k], func(ref string) string {
			name := envRef.FindStringSubmatch(ref)[1]
			val, ok := getenv(name)
			if !ok {
				missing = append(missing, name)
			}
			return val
		})
		if len(missing) > 0 {
			return nil, fmt.Errorf("env %s: %s is not set", k, strings.Join(missing, ", "))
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
