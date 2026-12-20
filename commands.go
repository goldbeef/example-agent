package main

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"example-agent/agent"
)

// Slash commands: a line whose first word is /name is handled by the agent itself, without a model
// call. /<skill> <task> runs a task with that skill. See "Slash commands" in docs/implementation.md.

// commandWord is a command's first word: "/" plus the characters allowed in skill names.
// MCP prompts are /<server>:<prompt>; the ":" keeps them apart from skills and paths.
var commandWord = regexp.MustCompile(`^/([a-z0-9][a-z0-9-]*|[A-Za-z0-9_.-]+:[A-Za-z0-9_.-]+)$`)

// parseSlash splits "/name args" into name and args. ok is false when the line is not a command,
// for example a path such as "/etc/hosts is …".
func parseSlash(line string) (name, args string, ok bool) {
	first, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
	m := commandWord.FindStringSubmatch(first)
	if m == nil {
		return "", "", false
	}
	return m[1], strings.TrimSpace(rest), true
}

// commands holds what the slash commands need from the running agent.
type commands struct {
	out    io.Writer
	skills []agent.Skill
	mcp    mcpSetup
	// builtinTools are the agent's tool names before MCP tools were added, so /mcp shows the same
	// agent-side names as a normal start.
	builtinTools map[string]bool

	session *sessionCommands // /usage, /compact, /plan, /clear; nil in tests that don't need them
}

var builtinCommands = []struct{ name, help string }{
	{"help", "list the commands"},
	{"usage", "tokens used, and how full the context is"},
	{"compact", "compact the history now; text after it says what to keep"},
	{"plan", "show the current plan"},
	{"clear", "start a new session (the current one stays saved)"},
	{"mcp", "show the MCP servers and their tools"},
	{"logout", "sign out of a remote MCP server"},
	{"skills", "list the skills"},
	{"exit", "quit"},
}

func isBuiltin(name string) bool {
	for _, c := range builtinCommands {
		if c.name == name {
			return true
		}
	}
	return false
}

// menu lists every command with what it does: built-in first, then one per skill (sorted).
func (c *commands) menu() []suggestion {
	var out []suggestion
	for _, b := range builtinCommands {
		out = append(out, suggestion{"/" + b.name, b.help})
	}
	var skills []suggestion
	for _, s := range c.skills {
		if !isBuiltin(s.Name) {
			skills = append(skills, suggestion{"/" + s.Name, "skill: " + truncate(firstLine(s.Description), 60)})
		}
	}
	sort.Slice(skills, func(i, j int) bool { return skills[i].Text < skills[j].Text })
	return append(append(out, skills...), c.promptMenu()...)
}

// complete gives the menu entries for what has been typed: only while the first word of a line
// starting with "/" is being typed, and only the commands that start with it.
// While a word starting with "@" is typed, it gives the MCP resources instead (see completeMention).
// start is where the replaced text begins, in runes.
func (c *commands) complete(line string) (items []suggestion, start int) {
	if items, start, ok := c.completeMention(line); ok {
		return items, start
	}
	if !strings.HasPrefix(line, "/") || strings.ContainsAny(line, " \t") {
		return nil, 0
	}
	var out []suggestion
	for _, s := range c.menu() {
		if strings.HasPrefix(s.Text, line) {
			out = append(out, s)
		}
	}
	return out, 0
}

// handle runs a slash command. It returns the task to send to the model (for /<skill> <task>),
// or "" when the command was handled here; quit is true for /exit.
func (c *commands) handle(name, args string) (task string, quit bool) {
	switch name {
	case "exit":
		return "", true
	case "help":
		fmt.Fprintln(c.out, "Commands (typing / shows them as a menu):")
		for _, b := range builtinCommands {
			fmt.Fprintf(c.out, "  /%-14s %s\n", b.name, b.help)
		}
		for _, s := range c.skills {
			if !isBuiltin(s.Name) {
				fmt.Fprintf(c.out, "  /%-14s %s\n", s.Name+" <task>", "run the task with the "+s.Name+" skill")
			}
		}
		for _, p := range c.promptMenu() {
			fmt.Fprintf(c.out, "  %-15s %s\n", p.Text, p.Description)
		}
		if len(c.mentionables()) > 0 {
			fmt.Fprintln(c.out, "Write @<server>:<uri> in a message to attach an MCP resource (typing @ shows them).")
		}
		fmt.Fprintln(c.out, "Anything else is sent to the model.")
		return "", false
	case "skills":
		if len(c.skills) == 0 {
			fmt.Fprintf(c.out, "No skills. Add folders with a SKILL.md to %s and restart.\n", agent.SkillsDir)
			return "", false
		}
		for _, s := range c.skills {
			fmt.Fprintf(c.out, "  %s  (%s)\n      %s\n", s.Name, s.Dir, s.Description)
			if isBuiltin(s.Name) {
				fmt.Fprintf(c.out, "      /%s is a built-in command, so this skill is used only when the model picks it.\n", s.Name)
			}
		}
		return "", false
	case "mcp":
		if args != "" {
			fmt.Fprintln(c.out, "Usage: /mcp")
			return "", false
		}
		if len(c.mcp.servers) == 0 {
			fmt.Fprintln(c.out, "MCP:", c.mcp.banner)
			return "", false
		}
		for i, srv := range c.mcp.servers {
			if i > 0 {
				fmt.Fprintln(c.out)
			}
			printMCPServer(c.out, srv, c.builtinTools)
		}
		return "", false
	case "logout":
		c.logout(args)
		return "", false
	case "usage", "compact", "plan", "clear":
		if c.session == nil {
			fmt.Fprintf(c.out, "/%s is not available here.\n", name)
			return "", false
		}
		c.session.handle(c.out, name, args)
		return "", false
	}
	if strings.Contains(name, ":") {
		return c.runPrompt(name, args), false
	}
	for _, s := range c.skills {
		if s.Name == name {
			if args == "" {
				fmt.Fprintf(c.out, "Usage: /%s <task>   (runs the task with the %s skill)\n", name, name)
				return "", false
			}
			return agent.SkillTaskPrompt(name, args), false
		}
	}
	fmt.Fprintf(c.out, "Unknown command /%s. Type /help for the list.\n", name)
	return "", false
}
