package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"example-agent/agent"
)

// mcpSetup is what startMCP hands back to main.
type mcpSetup struct {
	tools    []agent.Tool
	info     map[string]agent.MCPToolInfo // agent tool name → server and tool, for the confirmation prompt
	banner   string                       // the "MCP:" line of the startup banner
	warnings []string
	servers  []mcpServer // as started, for /mcp
	close    func()      // stops the servers and closes their log files
}

// mcpServer is one configured server after the start attempt.
type mcpServer struct {
	name   string
	config agent.MCPServerConfig
	client *agent.MCPClient // as first started; nil if it did not start
	server *agent.MCPServer // wraps client and restarts the server if it exits; nil if it did not start
	tools  []agent.MCPTool
	err    error

	resources []agent.MCPResource         // as listed at startup (for the @ menu and -mcp)
	templates []agent.MCPResourceTemplate //
	prompts   []agent.MCPPrompt           //
	listErrs  []string                    // resources or prompts that could not be listed
}

// listExtras reads the resources and prompts of a started server. Failures are noted, not fatal:
// the tools still work.
func (srv *mcpServer) listExtras() {
	ctx := context.Background()
	var err error
	if srv.resources, err = srv.client.ListResources(ctx); err != nil {
		srv.listErrs = append(srv.listErrs, err.Error())
	}
	if srv.templates, err = srv.client.ListResourceTemplates(ctx); err != nil {
		srv.listErrs = append(srv.listErrs, err.Error())
	}
	if srv.prompts, err = srv.client.ListPrompts(ctx); err != nil {
		srv.listErrs = append(srv.listErrs, err.Error())
	}
}

// launchMCP reads .agent/mcp.json, asks the user before starting anything (the file is part of the
// workspace, so it may come from someone else's repository) and starts the servers in parallel.
// status is "" when servers were started, otherwise why not. close stops them and closes their logs.
// Both a normal start (startMCP) and -mcp (runMCPInfo) go through here, so they behave the same.
func launchMCP(root string, readLine func(prompt string) (string, error)) (servers []mcpServer, status string, close func(), err error) {
	close = func() {}
	cfg, err := agent.LoadMCPConfig(filepath.Join(root, agent.MCPConfigFile))
	if err != nil {
		return nil, "not started", close, err
	}
	names := cfg.Names()
	if len(names) == 0 {
		return nil, "none (configure servers in " + agent.MCPConfigFile + ")", close, nil
	}

	fmt.Printf("This workspace configures MCP servers (%s). Starting them:\n", agent.MCPConfigFile)
	for _, n := range names {
		fmt.Printf("    %s: %s\n", n, serverAction(cfg.Servers[n]))
	}
	if ans, _ := readLine("  Start them? [y/N] "); !strings.EqualFold(ans, "y") {
		return nil, "not started (declined)", close, nil
	}

	oauth := newOAuth(readLine)
	servers = make([]mcpServer, len(names))
	logs := make([]*os.File, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		servers[i] = mcpServer{name: n, config: cfg.Servers[n]}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			srv := &servers[i]
			defer func() {
				if srv.err == nil && srv.client != nil {
					srv.listExtras()
				}
			}()
			if srv.config.Remote() {
				url, headers, oc, err := agent.MCPRemote(srv.config, os.LookupEnv)
				if err != nil {
					srv.err = err
					return
				}
				// No process, so nothing to restart: the client renews an expired session itself.
				if srv.client, srv.err = agent.ConnectMCP(context.Background(), srv.name, url, headers, oauth, oc); srv.err != nil {
					return
				}
				srv.server = agent.NewMCPServer(srv.client, func(context.Context) (*agent.MCPClient, error) {
					return nil, errors.New("a remote server is not restarted")
				})
				srv.tools, srv.err = srv.client.ListTools(context.Background())
				return
			}
			env, err := agent.MCPEnv(srv.config, os.LookupEnv, os.Environ())
			if err != nil {
				srv.err = err
				return
			}
			// The server's own log output goes to a file, not into the conversation.
			logPath := filepath.Join(root, ".agent", "mcp-"+safeFileName(srv.name)+".log")
			logs[i], err = os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				srv.err = err
				return
			}
			logFile := logs[i]
			start := func(ctx context.Context) (*agent.MCPClient, error) {
				return agent.StartMCP(ctx, srv.name, root, srv.config.Command, srv.config.Args, env, logFile)
			}
			if srv.client, srv.err = start(context.Background()); srv.err != nil {
				return
			}
			// Restarts use the same command line and environment the user approved above.
			srv.server = agent.NewMCPServer(srv.client, func(ctx context.Context) (*agent.MCPClient, error) {
				fmt.Fprintf(logFile, "\n--- %s example-agent: the server had exited; starting it again ---\n", time.Now().Format(time.RFC3339))
				return start(ctx)
			})
			srv.tools, srv.err = srv.client.ListTools(context.Background())
		}(i)
	}
	wg.Wait()

	close = func() {
		var wg sync.WaitGroup
		for _, srv := range servers {
			if srv.server != nil {
				wg.Add(1)
				go func(s *agent.MCPServer) { defer wg.Done(); s.Close() }(srv.server)
			}
		}
		wg.Wait()
		for _, f := range logs {
			if f != nil {
				f.Close()
			}
		}
	}
	return servers, "", close, nil
}

// startMCP starts the configured servers and turns their tools into agent tools.
// taken holds the names of the tools the agent already has.
func startMCP(root string, taken map[string]bool, readLine func(prompt string) (string, error)) mcpSetup {
	servers, status, close, err := launchMCP(root, readLine)
	setup := mcpSetup{banner: status, close: close, info: map[string]agent.MCPToolInfo{}, servers: servers}
	if err != nil {
		setup.warnings = append(setup.warnings, err.Error())
	}
	if status != "" {
		return setup
	}
	var parts []string
	withResources := map[string]agent.MCPResourceSource{}
	for _, srv := range servers {
		if srv.err != nil {
			parts = append(parts, fmt.Sprintf("%s (failed)", srv.name))
			setup.warnings = append(setup.warnings, fmt.Sprintf("MCP server %s: %v", srv.name, srv.err))
			continue
		}
		srv.server.OnRestart = printRestart
		tools, info, warnings := agent.MCPTools(srv.name, srv.server, srv.config, srv.tools, taken)
		setup.tools = append(setup.tools, tools...)
		for k, v := range info {
			setup.info[k] = v
		}
		for _, w := range warnings {
			setup.warnings = append(setup.warnings, fmt.Sprintf("MCP server %s: %s", srv.name, w))
		}
		for _, e := range srv.listErrs {
			setup.warnings = append(setup.warnings, fmt.Sprintf("MCP server %s: %s", srv.name, e))
		}
		if srv.client.Has("resources") {
			withResources[srv.name] = srv.server
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", srv.name, serverCounts(srv, len(tools))))
	}
	// Two tools for all servers' resources, only when some server has them.
	setup.tools = append(setup.tools, agent.MCPResourceTools(withResources)...)
	setup.banner = strings.Join(parts, ", ")
	return setup
}

// serverCounts is "4 tools, 3 resources, 2 prompts", leaving out what the server doesn't have.
func serverCounts(srv mcpServer, tools int) string {
	out := fmt.Sprintf("%d tools", tools)
	if n := len(srv.resources) + len(srv.templates); n > 0 {
		out += fmt.Sprintf(", %d resources", n)
	}
	if n := len(srv.prompts); n > 0 {
		out += fmt.Sprintf(", %d prompts", n)
	}
	return out
}

// newOAuth sets up OAuth sign-in for remote servers: tokens in the user's config directory, the
// user asked before a browser opens. Sign-ins run one at a time, so questions don't mix.
func newOAuth(readLine func(prompt string) (string, error)) *agent.MCPOAuth {
	o := &agent.MCPOAuth{
		Approve: func(server, host string) bool {
			ans, _ := readLine(fmt.Sprintf("  MCP server %s wants you to sign in at %s. Open the browser? [y/N] ", server, host))
			return strings.EqualFold(strings.TrimSpace(ans), "y")
		},
		Open:   openBrowser,
		Notify: func(msg string) { fmt.Println("  " + msg) },
	}
	if path, err := agent.DefaultOAuthStorePath(); err == nil {
		o.Store = &agent.OAuthStore{Path: path}
	} // without a config directory, sign-ins still work but are not remembered
	return o
}

// openBrowser opens an http(s) URL with the system's browser. The URL is passed as one argument, never
// through a shell.
func openBrowser(u string) error {
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return fmt.Errorf("not a web URL: %s", u)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// printRestart tells the user that a server is being started again (it runs during a task).
func printRestart(server string, done bool, err error) {
	switch {
	case !done:
		fmt.Printf("\n  🔄 MCP server %s had exited; starting it again…\n", server)
	case err != nil:
		fmt.Printf("  ⚠️  MCP server %s could not be restarted: %v\n", server, err)
	default:
		fmt.Printf("  🔄 MCP server %s is running again\n", server)
	}
}

func commandLine(s agent.MCPServerConfig) string {
	if s.Remote() {
		return s.URL // as written in mcp.json: ${VAR} not resolved, so no secrets
	}
	return strings.Join(append([]string{s.Command}, s.Args...), " ")
}

// serverAction says what starting a server does, for the question before starting: run a command,
// or connect to a URL. Header names are shown, their values (tokens) never.
func serverAction(s agent.MCPServerConfig) string {
	if !s.Remote() {
		return "run " + commandLine(s)
	}
	out := "connect to " + s.URL
	if len(s.Headers) > 0 {
		var names []string
		for k := range s.Headers {
			names = append(names, k)
		}
		sort.Strings(names)
		out += " (sending headers " + strings.Join(names, ", ") + ")"
	}
	return out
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
	fmt.Printf("  ⚠️  the agent wants to call MCP tool %s on server %s with:\n%s\n",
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
