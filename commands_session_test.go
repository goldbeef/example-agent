package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"

	"example-agent/agent"
)

// sessionTest sets up the session commands around an agent whose history has two turns.
func sessionTest(t *testing.T, out *strings.Builder) (*commands, *sessionCommands, *agent.Agent) {
	t.Helper()
	dir := t.TempDir()
	a := agent.New(openai.NewClient(), "m", "system prompt", nil)
	a.ContextLimit = 32000
	hist := `[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"more"},{"role":"assistant","content":"sure"}]`
	path := filepath.Join(dir, "h.json")
	os.WriteFile(path, []byte(hist), 0o600)
	if _, err := a.LoadSession(path); err != nil {
		t.Fatal(err)
	}
	a.SessionUsage = agent.Usage{Calls: 2, Input: 12345, Cached: 2000, Output: 678}
	id := "20261220-100000"
	store := agent.SessionStore{Dir: filepath.Join(dir, "sessions")}
	s := &sessionCommands{
		agent: a, planner: &agent.Planner{}, prices: prices{input: 1, cached: 0.5, output: 2},
		sessions: store, id: &id,
		save:        func() { a.SaveSession(store.Path(id)) },
		cancellable: func(f func(context.Context)) { f(context.Background()) },
	}
	c := testCommands(out)
	c.session = s
	return c, s, a
}

func TestUsageCommand(t *testing.T) {
	var out strings.Builder
	c, _, _ := sessionTest(t, &out)
	c.handle("usage", "")
	got := out.String()
	for _, want := range []string{
		"Session 20261220-100000: 4 messages",
		"2 model calls · 12,345 in (2,000 cached) · 678 out · ~$0.0127",
		"of 32,000 tokens (0%); compacted automatically at 75% (24,000)",
		"System prompt (instructions, skills, memory): ~",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	out.Reset()
	c.handle("usage", "extra")
	if !strings.Contains(out.String(), "Usage: /usage") {
		t.Errorf("args: %s", out.String())
	}
}

func TestPlanCommand(t *testing.T) {
	var out strings.Builder
	c, s, _ := sessionTest(t, &out)
	c.handle("plan", "")
	if !strings.Contains(out.String(), "No plan yet") {
		t.Errorf("empty: %s", out.String())
	}
	out.Reset()
	s.planner.Tool().Run(context.Background(), json.RawMessage(`{"steps":[{"step":"read","status":"done"},{"step":"fix","status":"in_progress"}]}`))
	c.handle("plan", "")
	if got := out.String(); !strings.Contains(got, "📋 Plan") || !strings.Contains(got, "✅ read") || !strings.Contains(got, "▶️  fix") {
		t.Errorf("plan: %s", got)
	}
}

func TestClearCommand(t *testing.T) {
	var out strings.Builder
	c, s, a := sessionTest(t, &out)
	s.planner.Steps = []agent.PlanStep{{Step: "x", Status: "pending"}}
	c.handle("clear", "")
	if a.Messages() != 0 || a.SessionUsage.Calls != 0 || s.planner.Steps != nil {
		t.Errorf("after /clear: %d messages, usage %+v, plan %v", a.Messages(), a.SessionUsage, s.planner.Steps)
	}
	if *s.id == "20261220-100000" || !strings.Contains(out.String(), "example-agent -r 20261220-100000") {
		t.Errorf("id %s, output %s", *s.id, out.String())
	}
	if _, err := os.Stat(s.sessions.Path("20261220-100000")); err != nil {
		t.Errorf("the old session must be saved: %v", err)
	}
	out.Reset()
	c.handle("clear", "")
	if !strings.Contains(out.String(), "Nothing to clear") {
		t.Errorf("second /clear: %s", out.String())
	}
}

func TestCompactNothingToDo(t *testing.T) {
	var out strings.Builder
	c, _, _ := sessionTest(t, &out)
	c.handle("compact", "") // 2 turns, no tool outputs: no model call (the client has no server)
	if !strings.Contains(out.String(), "Nothing to compact (~") {
		t.Errorf("got %s", out.String())
	}
}

func TestLogoutCommand(t *testing.T) {
	var out strings.Builder
	c := testCommands(&out)
	c.handle("logout", "")
	if !strings.Contains(out.String(), "not started (declined)") {
		t.Errorf("MCP not started: %s", out.String())
	}

	out.Reset()
	c = docsCommands(t, &out) // a remote server without OAuth
	c.handle("logout", "")
	if !strings.Contains(out.String(), "No started MCP server signs in with OAuth") {
		t.Errorf("no OAuth servers: %s", out.String())
	}
	out.Reset()
	c.handle("logout", "docs")
	if !strings.Contains(out.String(), "Cannot sign out: docs does not use a sign-in") {
		t.Errorf("docs: %s", out.String())
	}
	out.Reset()
	c.handle("logout", "nope")
	if !strings.Contains(out.String(), "No started MCP server is called nope") {
		t.Errorf("unknown: %s", out.String())
	}
}
