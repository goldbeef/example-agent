// A minimal command-line AI agent that views, searches and edits files in a workspace directory.
//
// It uses the OpenAI Chat Completions format; environment variables select the model service:
//
//	LLM_BASE_URL  API base URL, default OpenAI (https://api.openai.com/v1)
//	LLM_API_KEY   API key; falls back to OPENAI_API_KEY if unset
//	LLM_MODEL     model name, default gpt-5.1
//	LLM_CONTEXT_TOKENS  token budget for the history, default 32000 (compacted at 75%)
//	LLM_PRICE_INPUT, LLM_PRICE_OUTPUT, LLM_PRICE_CACHED  optional, USD per million tokens, to show cost
//
// Usage:
//
//	export LLM_API_KEY=...
//	go run . [-c | -r id | -l] [workspace dir, default: current dir]
//	  -c resumes the most recent session, -r resumes a given one, -l lists saved sessions
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"example-agent/agent"
)

func main() {
	resume := flag.Bool("c", false, "resume the most recent session")
	resumeID := flag.String("r", "", "resume the session with this id (see -l)")
	list := flag.Bool("l", false, "list saved sessions and exit")
	mcpInfo := flag.Bool("mcp", false, "start the MCP servers in .agent/mcp.json, show their metadata and tools, and exit")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: example-agent [-c | -r id | -l | -mcp] [workspace dir, default: current dir]")
		flag.PrintDefaults()
	}
	flag.Parse()
	root := "."
	if flag.NArg() > 0 {
		root = flag.Arg(0)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Sessions: one file per session in .agent/sessions/, so starting a new one never overwrites an old one.
	sessions := agent.SessionStore{Dir: filepath.Join(root, ".agent", "sessions"), Keep: 50}
	if _, err := sessions.MigrateLegacy(filepath.Join(root, ".agent", "session.json")); err != nil {
		fmt.Fprintln(os.Stderr, "failed to migrate the old session file:", err)
	}
	if *list {
		listSessions(sessions)
		return
	}

	ws := agent.Workspace{Root: root}
	baseURL := getenv("LLM_BASE_URL", "https://api.openai.com/v1")
	model := getenv("LLM_MODEL", "gpt-5.1")
	opts := []option.RequestOption{option.WithBaseURL(baseURL)}
	if key := os.Getenv("LLM_API_KEY"); key != "" {
		opts = append(opts, option.WithAPIKey(key))
	}
	// Long-term memory lives in the workspace's .agent/memory.md and is appended to the system prompt at startup.
	mem := agent.Memory{Path: filepath.Join(root, ".agent", "memory.md")}
	memSection, err := mem.PromptSection()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to read long-term memory:", err)
		os.Exit(1)
	}
	// Input: line editing on a terminal (see input.go). Close restores the terminal on the way out.
	con := newConsole()
	defer con.Close()
	readLine := con.ReadLine
	// The running task's cancel function: Ctrl+C (a signal, or at a confirmation prompt) calls it.
	var mu sync.Mutex
	var cancelTask context.CancelFunc
	cancelRunningTask := func() bool {
		mu.Lock()
		cancel := cancelTask
		mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return cancel != nil
	}

	// Skills: only their descriptions go into the system prompt; load_skill fetches one when a task needs it.
	skillSet := agent.Skills{WS: ws}
	skills, skillWarnings, err := skillSet.Load()
	if err != nil {
		skillWarnings = append(skillWarnings, "failed to read "+agent.SkillsDir+": "+err.Error())
	}
	planner := &agent.Planner{OnUpdate: printPlan}
	tools := append(ws.Tools(), mem.Tools()...)
	tools = append(tools, planner.Tool())
	if len(skills) > 0 {
		tools = append(tools, skillSet.Tool(skills))
	}
	// MCP: tools from external servers in .agent/mcp.json, started only after the user approves.
	taken := map[string]bool{}
	for _, t := range tools {
		taken[t.Def.Name] = true
	}
	if *mcpInfo {
		code := runMCPInfo(root, taken, readLine)
		con.Close() // os.Exit skips deferred calls
		os.Exit(code)
	}
	builtinTools := map[string]bool{} // before MCP adds its names to taken, for /mcp
	for k := range taken {
		builtinTools[k] = true
	}
	mcpSet := startMCP(root, taken, readLine)
	defer mcpSet.close()
	tools = append(tools, mcpSet.tools...)
	a := agent.New(openai.NewClient(opts...), model, agent.SystemPrompt+agent.SkillsPromptSection(skills)+memSection, tools)
	contextTokens, err := strconv.Atoi(getenv("LLM_CONTEXT_TOKENS", "32000"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "LLM_CONTEXT_TOKENS must be a number:", err)
		os.Exit(1)
	}
	a.ContextLimit = contextTokens
	a.OnCompact = func(note string) { fmt.Println("  🗜️  " + note) }

	// Observability: every event goes to .agent/log.jsonl; a usage line is printed after each task.
	logPath := filepath.Join(root, ".agent", "log.jsonl")
	logFn, closeLog, err := agent.JSONLLogger(logPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to open the log:", err)
		os.Exit(1)
	}
	defer closeLog()
	a.Log = logFn
	prices, err := loadPrices()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Streaming: print the model's text as it arrives. streamed holds what the current model call
	// has printed, so after Run only the part not yet shown (e.g. a truncation note) is printed.
	var streamed strings.Builder
	a.OnText = func(delta string) {
		if streamed.Len() == 0 {
			fmt.Println()
		}
		streamed.WriteString(delta)
		fmt.Print(delta)
	}
	a.OnToolCall = func(name string, input json.RawMessage) {
		if streamed.Len() > 0 { // text the model wrote before deciding to call a tool
			fmt.Println()
			streamed.Reset()
		}
		fmt.Printf("  🔧 %s %s\n", name, truncate(string(input), 120))
	}
	a.Confirm = func(name string, input json.RawMessage) bool {
		if name == "forget" {
			var in struct{ Text string }
			_ = json.Unmarshal(input, &in)
			hits, _ := mem.Matches(in.Text)
			if len(hits) != 1 {
				return true // nothing would be removed; the tool explains why to the model
			}
			fmt.Printf("  ⚠️  the agent wants to remove this from long-term memory:\n    %s\n", hits[0])
		} else if name == "remember" {
			var in struct{ Fact string }
			_ = json.Unmarshal(input, &in)
			fmt.Printf("  ⚠️  the agent wants to save this to long-term memory (used in every future session):\n    %s\n",
				truncate(in.Fact, 400))
		} else if name == "run_command" {
			var in agent.CommandInput
			_ = json.Unmarshal(input, &in)
			fmt.Printf("  ⚠️  the agent wants to run a command in the workspace:\n    $ %s\n",
				strings.ReplaceAll(in.Command, "\n", "\n      "))
		} else if name == "edit_file" {
			var in agent.EditInput
			_ = json.Unmarshal(input, &in)
			fmt.Printf("  ⚠️  the agent wants to edit %s:\n%s\n%s\n", in.Path,
				prefixLines(truncate(in.OldText, 800), "    - "), prefixLines(truncate(in.NewText, 800), "    + "))
		} else if info, ok := mcpSet.info[name]; ok {
			confirmMCP(info, input)
		} else {
			var in struct{ Path, Content string }
			_ = json.Unmarshal(input, &in)
			fmt.Printf("  ⚠️  the agent wants to write %s (%d bytes):\n%s\n",
				in.Path, len(in.Content), indent(truncate(in.Content, 800)))
		}
		ans, err := readLine("  Allow? [y/N] ")
		if errors.Is(err, errAborted) { // Ctrl+C at the confirmation: refuse and stop the task
			fmt.Println("  ⏹️  cancelling…")
			cancelRunningTask()
			return false
		}
		return strings.EqualFold(ans, "y")
	}

	memInfo, memWarning := "empty", ""
	if entries, tokens, err := mem.Stats(); err == nil && entries > 0 {
		memInfo = fmt.Sprintf("loaded %s (%d entries)", mem.Path, entries)
		memWarning = memoryWarning(entries, tokens, contextTokens)
	}
	// Session persistence: saved to .agent/sessions/<id>.json after every turn.
	// -c resumes the most recent session, -r a given one; a resumed session keeps saving to its own file.
	sessionID := sessions.NewID()
	sessionInfo := "new session " + sessionID + " (-c resumes the latest, -l lists all)"
	resumed := false
	if *resume || *resumeID != "" {
		id := *resumeID
		if id == "" {
			if id, err = sessions.Latest(); err != nil {
				fmt.Fprintln(os.Stderr, "failed to list sessions:", err)
				os.Exit(1)
			}
		}
		if id == "" {
			sessionInfo = "no saved session found; new session " + sessionID
		} else {
			if _, err := os.Stat(sessions.Path(id)); err != nil {
				fmt.Fprintf(os.Stderr, "no session %q (use -l to list sessions)\n", id)
				os.Exit(1)
			}
			n, err := a.LoadSession(sessions.Path(id))
			if err != nil {
				fmt.Fprintln(os.Stderr, "failed to resume session:", err)
				os.Exit(1)
			}
			sessionID, resumed = id, true
			sessionInfo = fmt.Sprintf("resumed %s (%d messages)", id, n)
		}
	}

	// Before compaction replaces messages, keep the originals in <session>.archive.jsonl.
	// sessionID changes on /clear, so the path is looked up each time.
	a.Archive = func(e agent.ArchiveEntry) error { return agent.AppendArchive(sessions.ArchivePath(sessionID), e) }

	skillInfo := "none (add folders with a SKILL.md to " + agent.SkillsDir + ")"
	if len(skills) > 0 {
		var names []string
		for _, sk := range skills {
			names = append(names, sk.Name)
		}
		skillInfo = fmt.Sprintf("%d (%s)", len(skills), strings.Join(names, ", "))
	}
	fmt.Printf("File assistant started\n  Workspace: %s\n  Model:     %s @ %s\n  Memory:    %s\n  Skills:    %s\n  MCP:       %s\n  Session:   %s\n  Context:   %d-token budget\n  Log:       %s\n",
		root, model, baseURL, memInfo, skillInfo, mcpSet.banner, sessionInfo, contextTokens, logPath)
	for _, w := range skillWarnings {
		fmt.Println("  ⚠️  skill " + w)
	}
	for _, w := range mcpSet.warnings {
		fmt.Println("  ⚠️  " + w)
	}
	if memWarning != "" {
		fmt.Println(memWarning)
	}
	fmt.Println("Type a task, / for commands, or exit to quit.")
	if resumed {
		printRecent(a.Transcript(), 6)
	}
	// Ctrl+C: while a task runs, cancel just that task; at the prompt, quit as before.
	// (The session is saved after every turn, so quitting at the prompt loses nothing.)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	go func() {
		for range sigs {
			if !cancelRunningTask() {
				fmt.Println()
				mcpSet.close() // os.Exit skips deferred calls
				con.Close()
				os.Exit(0)
			}
			fmt.Print("\n  ⏹️  cancelling… (press Enter if a confirmation prompt is open)\n")
		}
	}()

	// Slash commands (/help, /usage, /mcp, /<skill> <task>, …) are handled here; only /compact and skills call the model.
	saveSession := func() {
		if err := a.SaveSession(sessions.Path(sessionID)); err != nil {
			fmt.Println("failed to save session:", err)
		} else if err := sessions.Prune(sessionID); err != nil {
			fmt.Println("failed to prune old sessions:", err)
		}
	}
	// runCancellable runs f with a context that Ctrl+C cancels (see the signal handler above).
	runCancellable := func(f func(ctx context.Context)) {
		ctx, cancel := context.WithCancel(context.Background())
		mu.Lock()
		cancelTask = cancel
		mu.Unlock()
		f(ctx)
		mu.Lock()
		cancelTask = nil
		mu.Unlock()
		cancel()
	}
	cmds := &commands{out: os.Stdout, skills: skills, mcp: mcpSet, builtinTools: builtinTools,
		session: &sessionCommands{agent: a, planner: planner, prices: prices, sessions: sessions,
			id: &sessionID, save: saveSession, cancellable: runCancellable}}
	con.SetCompleter(cmds.complete)

	// go-prompt (on a terminal) owns the prompt loop and calls handle once per line; it ends on
	// Ctrl+C or Ctrl+D at the prompt, or when handle returns true (exit, /exit).
	handle := func(input string) bool { // true: quit
		defer fmt.Println() // a blank line before the next prompt
		if input == "exit" {
			return true
		}
		fromServer := false // an MCP prompt's text: its @ references are not read
		if name, args, ok := parseSlash(input); ok {
			task, quit := cmds.handle(name, args)
			if quit {
				return true
			}
			if task == "" {
				return false
			}
			input, fromServer = task, strings.Contains(name, ":")
		}
		if input == "" {
			return false
		}
		if !fromServer {
			expanded, err := cmds.expandMentions(input)
			if err != nil {
				fmt.Println(err)
				return false
			}
			input = expanded
		}
		streamed.Reset()
		var reply string
		var err error
		runCancellable(func(ctx context.Context) { reply, err = a.Run(ctx, input) })
		switch {
		case errors.Is(err, context.Canceled):
			fmt.Println("\n  interrupted; the task stopped. Ask something else, or tell it to continue.")
		case err != nil:
			if streamed.Len() > 0 {
				fmt.Println()
			}
			fmt.Println("error:", err)
		case streamed.Len() > 0 && strings.HasPrefix(reply, streamed.String()):
			fmt.Println(strings.TrimPrefix(reply, streamed.String())) // already shown while streaming
		default:
			fmt.Println("\n" + reply)
		}
		if a.TaskUsage.Calls > 0 {
			fmt.Println(usageLine(a.TaskUsage, a.SessionUsage, prices))
		}
		// Save after every turn, so Ctrl+C or a crash loses at most the turn in progress.
		saveSession()
		return false
	}
	fmt.Println()
	_ = con.Loop("> ", handle) // Ctrl+C, Ctrl+D and the end of input all just end the program

}

// prices are USD per million tokens; zero means not configured.
type prices struct{ input, cached, output float64 }

// loadPrices reads LLM_PRICE_INPUT / LLM_PRICE_OUTPUT / LLM_PRICE_CACHED. There is no built-in
// price table on purpose: prices differ per model and change over time.
func loadPrices() (prices, error) {
	var p prices
	for _, v := range []struct {
		name string
		dst  *float64
	}{{"LLM_PRICE_INPUT", &p.input}, {"LLM_PRICE_OUTPUT", &p.output}, {"LLM_PRICE_CACHED", &p.cached}} {
		if s := os.Getenv(v.name); s != "" {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil || f < 0 {
				return p, fmt.Errorf("%s must be a non-negative number (USD per million tokens), got %q", v.name, s)
			}
			*v.dst = f
		}
	}
	if p.cached == 0 {
		p.cached = p.input // no cache discount configured
	}
	return p, nil
}

// usageLine summarizes one task's token usage, e.g.
// "📊 3 model calls · 5,210 in (3,840 cached) · 412 out · ~$0.0109 · session: 18,034 tokens".
func usageLine(task, session agent.Usage, p prices) string {
	calls := "call"
	if task.Calls != 1 {
		calls = "calls"
	}
	line := fmt.Sprintf("  📊 %d model %s · %s in", task.Calls, calls, commas(task.Input))
	if task.Cached > 0 {
		line += fmt.Sprintf(" (%s cached)", commas(task.Cached))
	}
	line += fmt.Sprintf(" · %s out", commas(task.Output))
	if c, ok := cost(task, p); ok {
		line += fmt.Sprintf(" · ~$%.4f", c)
	}
	return line + fmt.Sprintf(" · session: %s tokens", commas(session.Total()))
}

// cost is the price of u in USD; ok is false when no prices are configured.
func cost(u agent.Usage, p prices) (usd float64, ok bool) {
	if p.input == 0 && p.output == 0 {
		return 0, false
	}
	return (float64(u.Input-u.Cached)*p.input + float64(u.Cached)*p.cached + float64(u.Output)*p.output) / 1e6, true
}

// commas formats 12345 as "12,345".
func commas(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// memoryWarning returns a startup warning when long-term memory takes a large share of the context
// budget (it is sent with every request and never compacted), or "" when it is small enough.
func memoryWarning(entries, tokens, budget int) string {
	if budget <= 0 || tokens*10 <= budget {
		return ""
	}
	pct := tokens * 100 / budget
	w := fmt.Sprintf("  ⚠️  Long-term memory is large: %d entries, ~%s tokens (%d%% of the %s-token context budget).\n"+
		"     It is sent with every request. Remove outdated entries with forget, or edit .agent/memory.md.",
		entries, commas(tokens), pct, commas(budget))
	if pct >= 50 {
		w += "\n     Compaction cannot help: memory is never compacted, so little room is left for the conversation."
	}
	return w
}

// listSessions prints the saved sessions, most recent first.
func listSessions(store agent.SessionStore) {
	list, err := store.List()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to list sessions:", err)
		os.Exit(1)
	}
	if len(list) == 0 {
		fmt.Println("No saved sessions.")
		return
	}
	fmt.Printf("%-22s %-16s %5s  %s\n", "ID", "LAST USED", "MSGS", "FIRST MESSAGE")
	for _, s := range list {
		fmt.Printf("%-22s %-16s %5d  %s\n", s.ID, s.Modified.Format("2006-01-02 15:04"), s.Messages, s.Title)
	}
	fmt.Println("\nResume one with: example-agent -r <ID>")
}

// printPlan shows the agent's plan as a checklist each time it changes.
func printPlan(steps []agent.PlanStep) { printPlanTo(os.Stdout, steps) }

func printPlanTo(w io.Writer, steps []agent.PlanStep) {
	fmt.Fprintln(w, "  📋 Plan")
	for _, s := range steps {
		mark := "⬜"
		switch s.Status {
		case "done":
			mark = "✅"
		case "in_progress":
			mark = "▶️ "
		}
		fmt.Fprintf(w, "     %s %s\n", mark, s.Step)
	}
}

// printRecent shows the last n history entries so the user knows where the conversation left off.
// Tool results are skipped (they are usually long file contents).
func printRecent(entries []agent.Entry, n int) {
	var shown []agent.Entry
	for _, e := range entries {
		if e.Role != "tool" {
			shown = append(shown, e)
		}
	}
	if len(shown) == 0 {
		return
	}
	if len(shown) > n {
		fmt.Printf("\n—— last %d of %d messages from the previous session ——\n", n, len(shown))
		shown = shown[len(shown)-n:]
	} else {
		fmt.Println("\n—— previous session ——")
	}
	for _, e := range shown {
		text := truncate(strings.ReplaceAll(e.Text, "\n", " "), 200)
		switch {
		case strings.HasPrefix(e.Text, "🔧"):
			fmt.Println("  " + truncate(e.Text, 120))
		case e.Role == "user":
			fmt.Println("> " + text)
		default:
			fmt.Println(text)
		}
	}
	fmt.Println("—— end of previous session; carry on ——")
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// prefixLines puts prefix before every line, e.g. "- " for removed text and "+ " for added text.
func prefixLines(s, prefix string) string {
	if s == "" {
		return prefix + "(nothing)"
	}
	return prefix + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n"+prefix)
}

func indent(s string) string {
	return "    | " + strings.ReplaceAll(s, "\n", "\n    | ")
}
