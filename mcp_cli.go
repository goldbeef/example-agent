package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"example-agent/agent"
)

// mcpSetup is what startMCP hands back to main.
type mcpSetup struct {
	tools    []agent.Tool
	info     map[string]agent.MCPToolInfo // agent tool name → server and tool, for the confirmation prompt
	banner   string                       // the "MCP:" line of the startup banner
	warnings []string
	close    func() // stops the servers and closes their log files
}

// startMCP reads .agent/mcp.json, asks the user before starting anything (the file is part of the
// workspace, so it may come from someone else's repository), starts the servers in parallel and turns
// their tools into agent tools. taken holds the names of the tools the agent already has.
func startMCP(root string, taken map[string]bool, readLine func() (string, bool)) mcpSetup {
	setup := mcpSetup{banner: "none (configure servers in " + agent.MCPConfigFile + ")", close: func() {}}
	cfg, err := agent.LoadMCPConfig(filepath.Join(root, agent.MCPConfigFile))
	if err != nil {
		setup.banner = "not started"
		setup.warnings = append(setup.warnings, err.Error())
		return setup
	}
	names := cfg.Names()
	if len(names) == 0 {
		return setup
	}

	fmt.Printf("This workspace configures MCP servers (%s). Starting them runs:\n", agent.MCPConfigFile)
	for _, n := range names {
		s := cfg.Servers[n]
		fmt.Printf("    %s: %s\n", n, strings.Join(append([]string{s.Command}, s.Args...), " "))
	}
	fmt.Print("  Start them? [y/N] ")
	if ans, _ := readLine(); !strings.EqualFold(ans, "y") {
		setup.banner = "not started (declined)"
		return setup
	}

	type started struct {
		client *agent.MCPClient
		tools  []agent.MCPTool
		log    *os.File
		err    error
	}
	results := make([]started, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		go func(i int, n string) {
			defer wg.Done()
			s := cfg.Servers[n]
			env, err := agent.MCPEnv(s, os.LookupEnv, os.Environ())
			if err != nil {
				results[i].err = err
				return
			}
			// The server's own log output goes to a file, not into the conversation.
			logPath := filepath.Join(root, ".agent", "mcp-"+safeFileName(n)+".log")
			logFile, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				results[i].err = err
				return
			}
			results[i].log = logFile
			c, err := agent.StartMCP(context.Background(), n, root, s.Command, s.Args, env, logFile)
			if err != nil {
				results[i].err = err
				return
			}
			results[i].client = c
			results[i].tools, results[i].err = c.ListTools(context.Background())
		}(i, n)
	}
	wg.Wait()

	setup.info = map[string]agent.MCPToolInfo{}
	var parts []string
	var clients []*agent.MCPClient
	var logs []*os.File
	for i, n := range names {
		r := results[i]
		if r.log != nil {
			logs = append(logs, r.log)
		}
		if r.client != nil {
			clients = append(clients, r.client)
		}
		if r.err != nil {
			parts = append(parts, fmt.Sprintf("%s (failed)", n))
			setup.warnings = append(setup.warnings, fmt.Sprintf("MCP server %s: %v", n, r.err))
			continue
		}
		tools, info, warnings := agent.MCPTools(r.client, cfg.Servers[n], r.tools, taken)
		setup.tools = append(setup.tools, tools...)
		for k, v := range info {
			setup.info[k] = v
		}
		for _, w := range warnings {
			setup.warnings = append(setup.warnings, fmt.Sprintf("MCP server %s: %s", n, w))
		}
		parts = append(parts, fmt.Sprintf("%s (%d tools)", n, len(tools)))
	}
	setup.banner = strings.Join(parts, ", ")
	setup.close = func() {
		var wg sync.WaitGroup
		for _, c := range clients {
			wg.Add(1)
			go func(c *agent.MCPClient) { defer wg.Done(); c.Close() }(c)
		}
		wg.Wait()
		for _, f := range logs {
			f.Close()
		}
	}
	return setup
}

// confirmMCP shows exactly which MCP tool will run with which arguments.
func confirmMCP(info agent.MCPToolInfo, input json.RawMessage) {
	args := string(input)
	var pretty any
	if json.Unmarshal(input, &pretty) == nil {
		if b, err := json.MarshalIndent(pretty, "", "  "); err == nil {
			args = string(b)
		}
	}
	fmt.Printf("  ⚠️  the agent wants to call MCP tool %s on server %s with:\n%s\n  Allow? [y/N] ",
		info.Tool, info.Server, prefixLines(truncate(args, 800), "    "))
}

// safeFileName keeps a server name usable as part of a file name.
func safeFileName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, s)
}
