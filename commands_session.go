package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"example-agent/agent"
)

// /usage, /compact, /plan, /clear and /logout. See "More slash commands" in docs/implementation.md.

// sessionCommands is what these commands need from the running program.
type sessionCommands struct {
	agent    *agent.Agent
	planner  *agent.Planner
	prices   prices
	sessions agent.SessionStore
	id       *string // the current session id; /clear changes it
	// save writes the session file (and prunes old ones), reporting failures itself.
	save func()
	// cancellable runs f with a context that Ctrl+C cancels, like a task.
	cancellable func(f func(ctx context.Context))
}

func (s *sessionCommands) handle(out io.Writer, name, args string) {
	if args != "" && name != "compact" {
		fmt.Fprintf(out, "Usage: /%s\n", name)
		return
	}
	switch name {
	case "usage":
		s.usage(out)
	case "compact":
		s.compact(out, args)
	case "plan":
		if len(s.planner.Steps) == 0 {
			fmt.Fprintln(out, "No plan yet. The model makes one (update_plan) for tasks with several steps.")
			return
		}
		printPlanTo(out, s.planner.Steps)
	case "clear":
		s.clear(out)
	}
}

func (s *sessionCommands) usage(out io.Writer) {
	a := s.agent
	fmt.Fprintf(out, "Session %s: %d messages\n", *s.id, a.Messages())
	u := a.SessionUsage
	if u.Calls == 0 {
		fmt.Fprintln(out, "  Tokens:  no model calls yet in this session")
	} else {
		calls := "calls"
		if u.Calls == 1 {
			calls = "call"
		}
		line := fmt.Sprintf("  Tokens:  %d model %s · %s in", u.Calls, calls, commas(u.Input))
		if u.Cached > 0 {
			line += fmt.Sprintf(" (%s cached)", commas(u.Cached))
		}
		line += fmt.Sprintf(" · %s out", commas(u.Output))
		if c, ok := cost(u, s.prices); ok {
			line += fmt.Sprintf(" · ~$%.4f", c)
		}
		fmt.Fprintln(out, line+"  (since the agent started or /clear)")
	}
	used, limit := a.ContextTokens(), a.ContextLimit
	if limit > 0 {
		fmt.Fprintf(out, "  Context: ~%s of %s tokens (%d%%); compacted automatically at 75%% (%s)\n",
			commas(used), commas(limit), used*100/limit, commas(limit*3/4))
	} else {
		fmt.Fprintf(out, "  Context: ~%s tokens (no budget set, never compacted)\n", commas(used))
	}
	fmt.Fprintf(out, "  System prompt (instructions, skills, memory): ~%s tokens of that\n", commas(a.SystemTokens()))
}

func (s *sessionCommands) compact(out io.Writer, focus string) {
	if s.agent.Messages() == 0 {
		fmt.Fprintln(out, "Nothing to compact: the session is empty.")
		return
	}
	fmt.Fprintln(out, "  compacting… (Ctrl+C cancels)")
	var r agent.CompactResult
	var err error
	s.cancellable(func(ctx context.Context) { r, err = s.agent.Compact(ctx, focus) }) // OnCompact prints before → after
	changed := r.Elided || r.Summarized > 0
	switch {
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(out, "Compaction cancelled.")
	case err != nil:
		// OnCompact has already shown why summarizing failed.
	case !changed:
		fmt.Fprintf(out, "Nothing to compact (~%s tokens): no old tool outputs to remove, and too few turns to summarize (the last %d are always kept).\n", commas(r.Before), 2)
	case r.Summarized == 0:
		msg := "Only old tool outputs were removed: there are too few turns to summarize (the last 2 are always kept)"
		if strings.TrimSpace(focus) != "" {
			msg += ", so \"" + focus + "\" was not needed"
		}
		fmt.Fprintln(out, msg+".")
	}
	if changed {
		s.save() // so a restart does not bring the long history back
	}
}

func (s *sessionCommands) clear(out io.Writer) {
	if s.agent.Messages() == 0 {
		fmt.Fprintln(out, "Nothing to clear: the session is empty.")
		return
	}
	s.save() // normally already saved after the last turn
	old := *s.id
	*s.id = s.sessions.NewID()
	s.agent.Reset()
	s.planner.Steps = nil
	fmt.Fprintf(out, "Started a new session %s. The previous one is saved; resume it later with: example-agent -r %s\n", *s.id, old)
}

// logout signs out of a remote MCP server, or lists the servers that are signed in.
func (c *commands) logout(name string) {
	type oauthServer struct {
		srv      mcpServer
		signedIn bool
	}
	var list []oauthServer
	for _, srv := range c.mcp.servers {
		if srv.client == nil {
			continue
		}
		if in, ok := srv.client.SignedIn(); ok {
			list = append(list, oauthServer{srv, in})
		}
	}
	if name == "" {
		if len(list) == 0 {
			if len(c.mcp.servers) == 0 {
				fmt.Fprintln(c.out, "MCP:", c.mcp.banner)
			}
			fmt.Fprintln(c.out, "No started MCP server signs in with OAuth, so there is nothing to sign out of.")
			return
		}
		fmt.Fprintln(c.out, "MCP servers that sign in with OAuth:")
		for _, o := range list {
			state := "not signed in"
			if o.signedIn {
				state = "signed in"
			}
			fmt.Fprintf(c.out, "  %-14s %s\n", o.srv.name, state)
		}
		fmt.Fprintln(c.out, "Usage: /logout <server>")
		return
	}
	for _, srv := range c.mcp.servers {
		if srv.name != name {
			continue
		}
		if srv.client == nil {
			fmt.Fprintf(c.out, "MCP server %s did not start, so it is not signed in.\n", name)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		note, err := srv.client.Logout(ctx)
		if err != nil {
			fmt.Fprintln(c.out, "Cannot sign out:", err)
			return
		}
		fmt.Fprintf(c.out, "Signed out of %s: the saved token was removed, and %s.\n"+
			"Its tools stop working now; restart the agent to sign in again.\n", name, note)
		return
	}
	if len(c.mcp.servers) == 0 {
		fmt.Fprintln(c.out, "MCP:", c.mcp.banner)
		return
	}
	fmt.Fprintf(c.out, "No started MCP server is called %s. /logout without a name lists them.\n", name)
}
