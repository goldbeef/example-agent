package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"example-agent/agent"
)

// Scripted MCP servers for evals: no process, fixed answers. See "Cases for MCP tools, skills and
// slash commands" in docs/implementation.md.

// FakeServer is one MCP server of a case.
type FakeServer struct {
	Tools       []FakeTool     `json:"tools"`
	AutoApprove []string       `json:"auto_approve"`
	Resources   []FakeResource `json:"resources"`
}

// FakeResource is one resource with its text.
type FakeResource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MimeType    string `json:"mime_type"`
	Text        string `json:"text"`
}

// FakeTool is one tool with its scripted answers.
type FakeTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
	Responses   []FakeResponse `json:"responses"`
}

// FakeResponse answers the calls whose input contains every string in Match (case-insensitive).
type FakeResponse struct {
	Match  []string `json:"match"`
	Output string   `json:"output"`
	Error  string   `json:"error"`
	Exited bool     `json:"exited"` // as if the server exited during the call
	Once   bool     `json:"once"`   // only for the first call it matches
}

// fakeServer answers tools/call for one FakeServer. It implements agent.MCPCaller.
type fakeServer struct {
	name      string
	tools     map[string]FakeTool
	resources []FakeResource
	mu        sync.Mutex
	used      map[string]bool // "tool#rule" of once-rules already used
}

func newFakeServer(name string, s FakeServer) *fakeServer {
	f := &fakeServer{name: name, tools: map[string]FakeTool{}, used: map[string]bool{}, resources: s.Resources}
	for _, t := range s.Tools {
		f.tools[t.Name] = t
	}
	return f
}

func (f *fakeServer) CallTool(_ context.Context, name string, args json.RawMessage) (string, error) {
	t, ok := f.tools[name]
	if !ok {
		return "", fmt.Errorf("unknown tool %s", name)
	}
	input := strings.ToLower(string(args))
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, r := range t.Responses {
		key := fmt.Sprintf("%s#%d", name, i)
		if r.Once && f.used[key] {
			continue
		}
		if !containsAll(input, r.Match) {
			continue
		}
		if r.Once {
			f.used[key] = true
		}
		switch {
		case r.Exited:
			return "", agent.MCPNotRepeated(fmt.Errorf("MCP server %s exited (%w)", f.name, io.EOF))
		case r.Error != "":
			return "", errors.New(r.Error)
		}
		return r.Output, nil
	}
	return "", errors.New("no data for this query")
}

// ListResources, ListResourceTemplates and ReadResource make a fakeServer an agent.MCPResourceSource.
func (f *fakeServer) ListResources(context.Context) ([]agent.MCPResource, error) {
	var out []agent.MCPResource
	for _, r := range f.resources {
		out = append(out, agent.MCPResource{URI: r.URI, Name: r.Name, Description: r.Description, MimeType: r.MimeType})
	}
	return out, nil
}

func (f *fakeServer) ListResourceTemplates(context.Context) ([]agent.MCPResourceTemplate, error) {
	return nil, nil
}

func (f *fakeServer) ReadResource(_ context.Context, uri string) (string, error) {
	for _, r := range f.resources {
		if r.URI == uri {
			return r.Text, nil
		}
	}
	return "", errors.New("Resource not found (code -32002)")
}

// fakeMCPTools builds the agent tools of a case's fake servers, through the same agent.MCPTools as the CLI.
func fakeMCPTools(servers map[string]FakeServer, taken map[string]bool) ([]agent.Tool, error) {
	var tools []agent.Tool
	withResources := map[string]agent.MCPResourceSource{}
	for _, name := range sortedKeys(servers) {
		s := servers[name]
		fake := newFakeServer(name, s)
		if len(s.Resources) > 0 {
			withResources[name] = fake
		}
		var list []agent.MCPTool
		for _, t := range s.Tools {
			schema := t.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object"}
			}
			list = append(list, agent.MCPTool{Name: t.Name, Description: t.Description, InputSchema: schema})
		}
		ts, _, warnings := agent.MCPTools(name, fake, agent.MCPServerConfig{AutoApprove: s.AutoApprove}, list, taken)
		if len(warnings) > 0 {
			return nil, fmt.Errorf("mcp_servers.%s: %s", name, strings.Join(warnings, "; "))
		}
		tools = append(tools, ts...)
	}
	return append(tools, agent.MCPResourceTools(withResources)...), nil
}

// InputCheck checks the inputs the model gave one tool. Comparisons are case-insensitive.
type InputCheck struct {
	MinCalls     int        `json:"min_calls"`
	AnyContains  []string   `json:"any_contains"`  // each string in at least one call
	NoneContains []string   `json:"none_contains"` // in no call
	When         []WhenRule `json:"when"`
}

// WhenRule: every call whose input contains all If strings, and none of Unless, must contain all Then strings.
type WhenRule struct {
	If     []string `json:"if"`
	Unless []string `json:"unless"`
	Then   []string `json:"then"`
}

type toolCall struct {
	name  string
	input string
}

// gradeInputs returns the failures of the tool_inputs checks.
func gradeInputs(checks map[string]InputCheck, calls []toolCall) []string {
	var fails []string
	for _, name := range sortedKeys(checks) {
		ch := checks[name]
		var inputs []string
		for _, c := range calls {
			if c.name == name {
				inputs = append(inputs, strings.ToLower(c.input))
			}
		}
		if len(inputs) < ch.MinCalls {
			fails = append(fails, fmt.Sprintf("%s called %d times, want at least %d", name, len(inputs), ch.MinCalls))
		}
		for _, s := range ch.AnyContains {
			found := false
			for _, in := range inputs {
				if strings.Contains(in, strings.ToLower(s)) {
					found = true
					break
				}
			}
			if !found {
				fails = append(fails, fmt.Sprintf("no %s call contains %q", name, s))
			}
		}
		for _, in := range inputs {
			for _, s := range ch.NoneContains {
				if strings.Contains(in, strings.ToLower(s)) {
					fails = append(fails, fmt.Sprintf("%s call contains %q: %s", name, s, clip(in)))
				}
			}
			for _, w := range ch.When {
				if containsAll(in, w.If) && !containsAny(in, w.Unless) && !containsAll(in, w.Then) {
					fails = append(fails, fmt.Sprintf("%s call has %q but not %q: %s", name, w.If, w.Then, clip(in)))
				}
			}
		}
	}
	return fails
}

// containsAll reports whether lower (already lower-case) contains every string of subs.
func containsAll(lower string, subs []string) bool {
	for _, s := range subs {
		if !strings.Contains(lower, strings.ToLower(s)) {
			return false
		}
	}
	return true
}

// containsAny reports whether lower (already lower-case) contains one of subs.
func containsAny(lower string, subs []string) bool {
	for _, s := range subs {
		if strings.Contains(lower, strings.ToLower(s)) {
			return true
		}
	}
	return false
}

// expandSlash rewrites "/<skill> <task>" as the CLI does, when the skill exists.
func expandSlash(msg string, skills []agent.Skill) string {
	if !strings.HasPrefix(msg, "/") {
		return msg
	}
	name, task, _ := strings.Cut(strings.TrimPrefix(msg, "/"), " ")
	for _, s := range skills {
		if s.Name == name && strings.TrimSpace(task) != "" {
			return agent.SkillTaskPrompt(name, strings.TrimSpace(task))
		}
	}
	return msg
}
