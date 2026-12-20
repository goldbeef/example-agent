package main

import (
	"strings"
	"testing"

	"example-agent/agent"
)

func TestParseSlash(t *testing.T) {
	cases := []struct {
		line, name, args string
		ok               bool
	}{
		{"/mcp", "mcp", "", true},
		{"  /changelog   fixed the login bug ", "changelog", "fixed the login bug", true},
		{"/add-eval-case 测试端口", "add-eval-case", "测试端口", true},
		{"/etc/hosts 里写了什么？", "", "", false}, // a path, not a command
		{"/Users/me/a.txt", "", "", false},
		{"/MCP", "", "", false}, // command words are lowercase
		{"/", "", "", false},
		{"what does /mcp do", "", "", false},
		{"hello", "", "", false},
	}
	for _, c := range cases {
		name, args, ok := parseSlash(c.line)
		if name != c.name || args != c.args || ok != c.ok {
			t.Errorf("parseSlash(%q) = %q, %q, %v", c.line, name, args, ok)
		}
	}
}

func testCommands(out *strings.Builder) *commands {
	return &commands{out: out, skills: []agent.Skill{
		{Name: "mysql", Description: "How to query MySQL", Dir: ".agent/skills/mysql"},
		{Name: "changelog", Description: "How to add changelog entries", Dir: ".agent/skills/changelog"},
		{Name: "help", Description: "a skill shadowed by the built-in", Dir: ".agent/skills/help"},
	}, mcp: mcpSetup{banner: "not started (declined)"}}
}

func texts(ss []suggestion) string {
	var out []string
	for _, s := range ss {
		out = append(out, s.Text)
	}
	return strings.Join(out, " ")
}

// comp returns only the entries of a completion.
func comp(c *commands, line string) []suggestion {
	items, _ := c.complete(line)
	return items
}

func TestComplete(t *testing.T) {
	c := testCommands(&strings.Builder{})
	all, _ := c.complete("/")
	if got := texts(all); got != "/help /usage /compact /plan /clear /mcp /logout /skills /exit /changelog /mysql" {
		t.Errorf("/ → %s", got)
	}
	// Every entry says what it does; skills show their own description.
	want := map[string]string{"/mcp": "show the MCP servers and their tools", "/mysql": "skill: How to query MySQL"}
	for _, s := range all {
		if s.Description == "" {
			t.Errorf("%s has no description", s.Text)
		}
		if w, ok := want[s.Text]; ok && s.Description != w {
			t.Errorf("%s: description %q, want %q", s.Text, s.Description, w)
		}
	}
	if got := texts(comp(c, "/m")); got != "/mcp /mysql" {
		t.Errorf("/m → %s", got)
	}
	if got := texts(comp(c, "/ch")); got != "/changelog" {
		t.Errorf("/ch → %s", got)
	}
	for _, line := range []string{"", "hello", "/mcp foo", "/zzz", "/etc/hosts 里"} {
		if got := comp(c, line); len(got) != 0 {
			t.Errorf("%q → %v, want nothing", line, got)
		}
	}
}

func TestMenuDescriptionIsShort(t *testing.T) {
	c := &commands{skills: []agent.Skill{{Name: "long", Description: strings.Repeat("很长的说明", 30) + "\nsecond line"}}}
	d := comp(c, "/lon")[0].Description
	if n := len([]rune(d)); n > len("skill: ")+61 || strings.Contains(d, "\n") || !strings.HasSuffix(d, "…") {
		t.Errorf("description %q (%d runes)", d, n)
	}
}

func TestHandle(t *testing.T) {
	var out strings.Builder
	c := testCommands(&out)

	run := func(line string) (string, bool, string) {
		out.Reset()
		name, args, ok := parseSlash(line)
		if !ok {
			t.Fatalf("%q is not a command", line)
		}
		task, quit := c.handle(name, args)
		return task, quit, out.String()
	}

	if _, quit, _ := run("/exit"); !quit {
		t.Error("/exit must quit")
	}
	task, quit, text := run("/help")
	if task != "" || quit || !strings.Contains(text, "/mcp") || !strings.Contains(text, "/changelog <task>") ||
		strings.Contains(text, "/help <task>") {
		t.Errorf("/help: %q", text)
	}
	if _, _, text := run("/skills"); !strings.Contains(text, "mysql  (.agent/skills/mysql)\n      How to query MySQL") ||
		!strings.Contains(text, "/help is a built-in command") {
		t.Errorf("/skills: %q", text)
	}
	if _, _, text := run("/mcp"); text != "MCP: not started (declined)\n" {
		t.Errorf("/mcp without servers: %q", text)
	}

	// A skill command becomes a task for the model; without a task it explains itself.
	task, _, _ = run("/changelog fixed the login bug")
	if task != `Use the skill "changelog" for this task (call load_skill first): fixed the login bug` {
		t.Errorf("skill task = %q", task)
	}
	if task, _, text := run("/changelog"); task != "" || !strings.Contains(text, "Usage: /changelog <task>") {
		t.Errorf("skill without task: %q %q", task, text)
	}
	// Unknown commands stay local instead of reaching the model.
	if task, _, text := run("/mpc"); task != "" || !strings.Contains(text, "Unknown command /mpc") {
		t.Errorf("unknown: %q %q", task, text)
	}
}
