package main

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"example-agent/agent"
)

// MCP prompts as slash commands (/<server>:<prompt> args) and MCP resources attached with
// @<server>:<uri>. See "Resources and prompts" in docs/implementation.md.

// promptMenu lists every prompt of the started servers as /<server>:<prompt>.
func (c *commands) promptMenu() []suggestion {
	var out []suggestion
	for _, srv := range c.mcp.servers {
		if srv.err != nil {
			continue
		}
		for _, p := range srv.prompts {
			desc := "prompt: " + truncate(firstLine(orText(p.Title, p.Description)), 50)
			if u := p.Usage(); u != "" {
				desc += "  " + u
			}
			out = append(out, suggestion{"/" + srv.name + ":" + p.Name, desc})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Text < out[j].Text })
	return out
}

// runPrompt gets a prompt from its server and returns the text to send, or "" (after printing why).
func (c *commands) runPrompt(name, args string) string {
	server, promptName, _ := strings.Cut(name, ":")
	for _, srv := range c.mcp.servers {
		if srv.err != nil || srv.name != server {
			continue
		}
		for _, p := range srv.prompts {
			if p.Name != promptName {
				continue
			}
			values, err := parsePromptArgs(p, args)
			if err != nil {
				fmt.Fprintf(c.out, "%v\nUsage: /%s %s\n", err, name, p.Usage())
				for _, a := range p.Arguments {
					if a.Description != "" {
						fmt.Fprintf(c.out, "  %s: %s\n", a.Name, firstLine(a.Description))
					}
				}
				return ""
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			text, err := srv.server.GetPrompt(ctx, p.Name, values)
			if err != nil {
				fmt.Fprintf(c.out, "MCP server %s: prompt %s failed: %v\n", server, p.Name, err)
				return ""
			}
			// The text comes from the server, not from the user: show what is being sent.
			fmt.Fprintf(c.out, "  📝 prompt %s from %s:\n%s\n", p.Name, server, preview(text, 4))
			return text
		}
	}
	fmt.Fprintf(c.out, "Unknown command /%s. Type /help for the list.\n", name)
	return ""
}

// parsePromptArgs fills a prompt's arguments from the rest of the command line: name=value pairs,
// or positional words where the last argument takes the rest of the line. Quotes group words.
func parsePromptArgs(p agent.MCPPrompt, line string) (map[string]string, error) {
	words := splitQuoted(line)
	values := map[string]string{}
	if len(p.Arguments) == 0 {
		if len(words) > 0 {
			return nil, fmt.Errorf("prompt %s takes no arguments", p.Name)
		}
		return values, nil
	}
	known := map[string]bool{}
	for _, a := range p.Arguments {
		known[a.Name] = true
	}
	named := len(words) > 0
	for _, w := range words {
		k, _, ok := strings.Cut(w, "=")
		if !ok || !known[k] {
			named = false
			break
		}
	}
	if named {
		for _, w := range words {
			k, v, _ := strings.Cut(w, "=")
			values[k] = v
		}
	} else {
		for i, a := range p.Arguments {
			if i >= len(words) {
				break
			}
			if i == len(p.Arguments)-1 {
				values[a.Name] = strings.Join(words[i:], " ")
			} else {
				values[a.Name] = words[i]
			}
		}
	}
	for _, a := range p.Arguments {
		if a.Required && values[a.Name] == "" {
			return nil, fmt.Errorf("prompt %s needs %s", p.Name, a.Name)
		}
	}
	return values, nil
}

// splitQuoted splits on spaces, keeping "quoted text" (or key="quoted text") as one word.
func splitQuoted(s string) []string {
	var words []string
	var cur strings.Builder
	inQuote, has := false, false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
			has = true
		case (r == ' ' || r == '\t') && !inQuote:
			if has {
				words = append(words, cur.String())
				cur.Reset()
				has = false
			}
		default:
			cur.WriteRune(r)
			has = true
		}
	}
	if has {
		words = append(words, cur.String())
	}
	return words
}

// mentionables are the started servers that offer resources, by name.
func (c *commands) mentionables() map[string]mcpServer {
	out := map[string]mcpServer{}
	for _, srv := range c.mcp.servers {
		if srv.err == nil && srv.server != nil && srv.client.Has("resources") {
			out[srv.name] = srv
		}
	}
	return out
}

// mentionRef is @<server>:<uri> at the start of the text or after white space.
var mentionRef = regexp.MustCompile(`(^|\s)@([A-Za-z0-9_.-]+):(\S+)`)

// expandMentions reads each @<server>:<uri> of a server with resources and attaches it below the
// message. Anything else that starts with @ is left alone. A reference that can't be read is an error.
func (c *commands) expandMentions(input string) (string, error) {
	servers := c.mentionables()
	if len(servers) == 0 {
		return input, nil
	}
	var attachments []string
	seen := map[string]bool{}
	for _, m := range mentionRef.FindAllStringSubmatch(input, -1) {
		srv, ok := servers[m[2]]
		if !ok {
			continue
		}
		uri := resolveURI(m[3], srv.resources)
		ref := srv.name + ":" + uri
		if seen[ref] {
			continue
		}
		seen[ref] = true
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		text, err := srv.server.ReadResource(ctx, uri)
		cancel()
		if err != nil {
			return "", fmt.Errorf("cannot attach @%s: %v", ref, err)
		}
		fmt.Fprintf(c.out, "  📎 attached %s (%d characters)\n", ref, len([]rune(text)))
		attachments = append(attachments, fmt.Sprintf("<attached resource=%q>\n%s\n</attached>", ref, text))
	}
	if len(attachments) == 0 {
		return input, nil
	}
	return input + "\n\n" + strings.Join(attachments, "\n\n"), nil
}

// resolveURI drops punctuation that ends a sentence ("see @docs:file:///a.md.") when the URI
// without it is a listed resource and the URI with it is not.
func resolveURI(uri string, listed []agent.MCPResource) string {
	has := func(u string) bool {
		for _, r := range listed {
			if r.URI == u {
				return true
			}
		}
		return false
	}
	if has(uri) {
		return uri
	}
	if trimmed := strings.TrimRight(uri, ".,;:!?)"); trimmed != uri && has(trimmed) {
		return trimmed
	}
	return uri
}

// completeMention offers resources while the word being typed starts with "@". ok is false when
// the word is not a mention (or no server has resources), so other completion applies.
func (c *commands) completeMention(line string) (items []suggestion, start int, ok bool) {
	i := strings.LastIndexAny(line, " \t") + 1
	word := line[i:]
	if !strings.HasPrefix(word, "@") {
		return nil, 0, false
	}
	servers := c.mentionables()
	if len(servers) == 0 {
		return nil, 0, false
	}
	names := make([]string, 0, len(servers))
	for n := range servers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		for _, r := range servers[n].resources {
			text := "@" + n + ":" + r.URI
			if strings.HasPrefix(text, word) {
				items = append(items, suggestion{text, truncate(orText(r.Title, r.Name), 50)})
				if len(items) == 50 {
					return items, len([]rune(line[:i])), true
				}
			}
		}
	}
	return items, len([]rune(line[:i])), true
}

// preview shows the first lines of a text, indented.
func preview(text string, lines int) string {
	all := strings.Split(text, "\n")
	out := all
	if len(all) > lines {
		out = append(all[:lines:lines], fmt.Sprintf("… (%d more lines)", len(all)-lines))
	}
	for i, l := range out {
		out[i] = "    " + truncate(l, 160)
	}
	return strings.Join(out, "\n")
}

func orText(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
