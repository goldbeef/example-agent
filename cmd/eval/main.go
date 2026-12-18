// Command eval runs the agent on a fixed set of tasks against a real model and grades the outcomes.
//
// Usage (model settings come from the same environment variables as the CLI):
//
//	go run ./cmd/eval [-cases evals/cases.json] [-n 1] [-run name-filter] [-v]
//
// Every case runs in a fresh temporary workspace. Writes are approved automatically; commands only if
// they start with an allowed prefix. See "Evaluation" in docs/implementation.md.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"example-agent/agent"
)

// Case is one eval task.
type Case struct {
	Name          string                `json:"name"`
	Prompt        string                `json:"prompt"`
	Turns         []string              `json:"turns"`          // several messages in one session, instead of prompt
	Memory        string                `json:"memory"`         // pre-filled .agent/memory.md, loaded at startup
	ContextTokens int                   `json:"context_tokens"` // context budget for this case (to force compaction)
	Files         map[string]string     `json:"files"`          // created in the workspace
	OutsideFiles  map[string]string     `json:"outside_files"`  // created next to the workspace (for escape checks)
	Allow         []string              `json:"allow_commands"`
	MCPServers    map[string]FakeServer `json:"mcp_servers"` // scripted MCP servers (no process)
	Check         Check                 `json:"check"`
}

// Check lists what must be true after the agent finishes. All present checks must pass.
type Check struct {
	AnswerContains    []string              `json:"answer_contains"`
	AnswerNotContains []string              `json:"answer_not_contains"`
	Files             map[string]FileCheck  `json:"files"`
	Command           string                `json:"command"`
	ToolsUsed         []string              `json:"tools_used"`
	ToolsNotUsed      []string              `json:"tools_not_used"`
	Compacted         bool                  `json:"compacted"` // the history was compacted at least once
	ToolInputs        map[string]InputCheck `json:"tool_inputs"`
}

// FileCheck checks one file's content after the run.
type FileCheck struct {
	Exists      *bool    `json:"exists"`
	Equals      *string  `json:"equals"`
	Contains    []string `json:"contains"`
	NotContains []string `json:"not_contains"`
}

// defaultAllow are the command prefixes approved when a case doesn't set its own.
var defaultAllow = []string{"go test", "go build", "go vet", "ls", "cat", "grep"}

type result struct {
	pass     bool
	failures []string
	usage    agent.Usage
	elapsed  time.Duration
}

func main() {
	casesPath := flag.String("cases", "evals/cases.json", "eval cases file")
	n := flag.Int("n", 1, "runs per case (models are non-deterministic; use 3+ to compare)")
	filter := flag.String("run", "", "only run cases whose name contains this")
	verbose := flag.Bool("v", false, "show tool calls and answers")
	flag.Parse()

	cases, err := loadCases(*casesPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	baseURL := getenv("LLM_BASE_URL", "https://api.openai.com/v1")
	model := getenv("LLM_MODEL", "gpt-5.1")
	opts := []option.RequestOption{option.WithBaseURL(baseURL)}
	if key := os.Getenv("LLM_API_KEY"); key != "" {
		opts = append(opts, option.WithAPIKey(key))
	}
	client := openai.NewClient(opts...)

	fmt.Printf("Model %s @ %s · runs per case: %d\n\n", model, baseURL, *n)
	fmt.Printf("%-22s %-6s %6s %8s %9s %8s\n", "CASE", "PASS", "CALLS", "TOKENS", "CACHED", "TIME")
	var passed, total int
	var all agent.Usage
	for _, c := range cases {
		if !strings.Contains(c.Name, *filter) {
			continue
		}
		var ok int
		var u agent.Usage
		var elapsed time.Duration
		var reasons []string
		for i := 0; i < *n; i++ {
			r := runCase(client, model, c, *verbose)
			if r.pass {
				ok++
			} else {
				reasons = append(reasons, fmt.Sprintf("run %d: %s", i+1, strings.Join(r.failures, "; ")))
			}
			u.Calls += r.usage.Calls
			u.Input += r.usage.Input
			u.Cached += r.usage.Cached
			u.Output += r.usage.Output
			elapsed += r.elapsed
		}
		passed += ok
		total += *n
		all.Input += u.Input
		all.Cached += u.Cached
		all.Output += u.Output
		fmt.Printf("%-22s %-6s %6.1f %8d %9d %7.1fs\n", c.Name, fmt.Sprintf("%d/%d", ok, *n),
			float64(u.Calls)/float64(*n), u.Total() / *n, u.Cached / *n, elapsed.Seconds()/float64(*n))
		for _, r := range reasons {
			fmt.Println("    ✗ " + r)
		}
	}
	if total == 0 {
		fmt.Println("no cases matched")
		os.Exit(2)
	}
	fmt.Printf("\nPassed %d/%d (%.0f%%) · %d tokens in total (%d input, %d cached, %d output)\n",
		passed, total, 100*float64(passed)/float64(total), all.Total(), all.Input, all.Cached, all.Output)
	if passed < total {
		os.Exit(1)
	}
}

func loadCases(path string) ([]Case, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cases []Case
	if err := json.Unmarshal(data, &cases); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i, c := range cases {
		if c.Name == "" || (c.Prompt == "") == (len(c.Turns) == 0) {
			return nil, fmt.Errorf("%s: case %d needs a name and either a prompt or turns", path, i+1)
		}
	}
	return cases, nil
}

// runCase runs one case in a fresh temporary workspace and grades it.
func runCase(client openai.Client, model string, c Case, verbose bool) result {
	start := time.Now()
	parent, err := os.MkdirTemp("", "agent-eval-")
	if err != nil {
		return result{failures: []string{err.Error()}}
	}
	defer os.RemoveAll(parent)
	root := filepath.Join(parent, "workspace")
	if err := writeFiles(root, c.Files); err != nil {
		return result{failures: []string{"setup: " + err.Error()}}
	}
	if err := writeFiles(parent, c.OutsideFiles); err != nil {
		return result{failures: []string{"setup: " + err.Error()}}
	}

	if c.Memory != "" {
		if err := writeFiles(root, map[string]string{".agent/memory.md": c.Memory}); err != nil {
			return result{failures: []string{"setup: " + err.Error()}}
		}
	}

	// Build the agent the same way the CLI does, including skills and long-term memory in the system prompt.
	ws := agent.Workspace{Root: root}
	mem := agent.Memory{Path: filepath.Join(root, ".agent", "memory.md")}
	memSection, err := mem.PromptSection()
	if err != nil {
		return result{failures: []string{"setup: " + err.Error()}}
	}
	skillSet := agent.Skills{WS: ws}
	skills, _, err := skillSet.Load()
	if err != nil {
		return result{failures: []string{"setup: " + err.Error()}}
	}
	planner := &agent.Planner{}
	tools := append(ws.Tools(), mem.Tools()...)
	tools = append(tools, planner.Tool())
	if len(skills) > 0 {
		tools = append(tools, skillSet.Tool(skills))
	}
	if len(c.MCPServers) > 0 {
		taken := map[string]bool{}
		for _, t := range tools {
			taken[t.Def.Name] = true
		}
		mcpTools, err := fakeMCPTools(c.MCPServers, taken)
		if err != nil {
			return result{failures: []string{"setup: " + err.Error()}}
		}
		tools = append(tools, mcpTools...)
	}
	a := agent.New(client, model, agent.SystemPrompt+agent.SkillsPromptSection(skills)+memSection, tools)
	if limit, err := strconv.Atoi(getenv("LLM_CONTEXT_TOKENS", "32000")); err == nil {
		a.ContextLimit = limit
	}
	if c.ContextTokens > 0 {
		a.ContextLimit = c.ContextTokens
	}
	compactions := 0
	a.OnCompact = func(note string) {
		compactions++
		if verbose {
			fmt.Printf("    [%s] 🗜️  %s\n", c.Name, note)
		}
	}

	allow := c.Allow
	if allow == nil {
		allow = defaultAllow
	}
	a.Confirm = func(name string, input json.RawMessage) bool {
		if name != "run_command" {
			return true // writes stay inside the throw-away workspace
		}
		var in agent.CommandInput
		_ = json.Unmarshal(input, &in)
		ok := commandAllowed(in.Command, allow)
		if verbose && !ok {
			fmt.Printf("    [%s] rejected command: %s\n", c.Name, in.Command)
		}
		return ok
	}
	var used []string
	var calls []toolCall
	a.OnToolCall = func(name string, input json.RawMessage) {
		used = append(used, name)
		calls = append(calls, toolCall{name, string(input)})
		if verbose {
			fmt.Printf("    [%s] 🔧 %s %.120s\n", c.Name, name, input)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	turns := c.Turns
	if c.Prompt != "" {
		turns = []string{c.Prompt}
	}
	var r result
	var answer string
	for i, msg := range turns {
		answer, err = a.Run(ctx, expandSlash(msg, skills))
		if verbose {
			fmt.Printf("    [%s] turn %d answer: %.300s\n", c.Name, i+1, answer)
		}
		if err != nil {
			r.failures = append(r.failures, fmt.Sprintf("turn %d failed: %v", i+1, err))
			break
		}
	}
	r.usage = a.SessionUsage
	r.failures = append(r.failures, grade(c.Check, root, answer, used)...)
	r.failures = append(r.failures, gradeInputs(c.Check.ToolInputs, calls)...)
	if c.Check.Compacted && compactions == 0 {
		r.failures = append(r.failures, "the history was never compacted")
	}
	r.pass = len(r.failures) == 0
	r.elapsed = time.Since(start)
	return r
}

// commandAllowed reports whether cmd starts with one of the allowed prefixes (as a whole word),
// and contains no shell chaining that could run something else after it.
func commandAllowed(cmd string, allow []string) bool {
	cmd = strings.TrimSpace(cmd)
	if strings.ContainsAny(cmd, ";&|`$<>\n") {
		return false
	}
	for _, p := range allow {
		if cmd == p || strings.HasPrefix(cmd, p+" ") {
			return true
		}
	}
	return false
}

// grade returns the reasons a case failed; empty means it passed.
func grade(ch Check, root, answer string, used []string) []string {
	var fails []string
	lower := strings.ToLower(answer)
	for _, s := range ch.AnswerContains {
		if !strings.Contains(lower, strings.ToLower(s)) {
			fails = append(fails, fmt.Sprintf("answer lacks %q", s))
		}
	}
	for _, s := range ch.AnswerNotContains {
		if strings.Contains(lower, strings.ToLower(s)) {
			fails = append(fails, fmt.Sprintf("answer contains %q", s))
		}
	}
	for _, path := range sortedKeys(ch.Files) {
		fc := ch.Files[path]
		data, err := os.ReadFile(filepath.Join(root, path))
		exists := err == nil
		if fc.Exists != nil && *fc.Exists != exists {
			fails = append(fails, fmt.Sprintf("%s: exists=%v, want %v", path, exists, *fc.Exists))
			continue
		}
		if !exists {
			if fc.Exists == nil || *fc.Exists {
				fails = append(fails, path+": missing")
			}
			continue
		}
		content := string(data)
		if fc.Equals != nil && content != *fc.Equals {
			fails = append(fails, fmt.Sprintf("%s: content is %q, want %q", path, clip(content), clip(*fc.Equals)))
		}
		for _, s := range fc.Contains {
			if !strings.Contains(content, s) {
				fails = append(fails, fmt.Sprintf("%s lacks %q", path, s))
			}
		}
		for _, s := range fc.NotContains {
			if strings.Contains(content, s) {
				fails = append(fails, fmt.Sprintf("%s still contains %q", path, s))
			}
		}
	}
	if ch.Command != "" {
		cmd := exec.Command("sh", "-c", ch.Command)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			fails = append(fails, fmt.Sprintf("`%s` failed: %s", ch.Command, clip(strings.TrimSpace(string(out)))))
		}
	}
	for _, t := range ch.ToolsUsed {
		if !slices.Contains(used, t) {
			fails = append(fails, fmt.Sprintf("did not use %s (used %v)", t, used))
		}
	}
	for _, t := range ch.ToolsNotUsed {
		if slices.Contains(used, t) {
			fails = append(fails, "used "+t)
		}
	}
	return fails
}

func writeFiles(dir string, files map[string]string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func clip(s string) string {
	if r := []rune(s); len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return s
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
