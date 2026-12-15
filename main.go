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
//	go run . [-c] [workspace dir, default: current dir]    -c resumes the last session
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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
	resume := flag.Bool("c", false, "resume the last session")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: example-agent [-c] [workspace dir, default: current dir]")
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
	planner := &agent.Planner{OnUpdate: printPlan}
	tools := append(ws.Tools(), mem.Tools()...)
	tools = append(tools, planner.Tool())
	a := agent.New(openai.NewClient(opts...), model, agent.SystemPrompt+memSection, tools)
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

	stdin := bufio.NewReader(os.Stdin)
	readLine := func() (string, bool) {
		line, err := stdin.ReadString('\n')
		if err != nil && line == "" {
			return "", false
		}
		return strings.TrimSpace(line), true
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
			fmt.Printf("  ⚠️  the agent wants to remove this from long-term memory:\n    %s\n  Allow? [y/N] ", hits[0])
		} else if name == "remember" {
			var in struct{ Fact string }
			_ = json.Unmarshal(input, &in)
			fmt.Printf("  ⚠️  the agent wants to save this to long-term memory (used in every future session):\n    %s\n  Allow? [y/N] ",
				truncate(in.Fact, 400))
		} else if name == "run_command" {
			var in agent.CommandInput
			_ = json.Unmarshal(input, &in)
			fmt.Printf("  ⚠️  the agent wants to run a command in the workspace:\n    $ %s\n  Allow? [y/N] ",
				strings.ReplaceAll(in.Command, "\n", "\n      "))
		} else if name == "edit_file" {
			var in agent.EditInput
			_ = json.Unmarshal(input, &in)
			fmt.Printf("  ⚠️  the agent wants to edit %s:\n%s\n%s\n  Allow? [y/N] ", in.Path,
				prefixLines(truncate(in.OldText, 800), "    - "), prefixLines(truncate(in.NewText, 800), "    + "))
		} else {
			var in struct{ Path, Content string }
			_ = json.Unmarshal(input, &in)
			fmt.Printf("  ⚠️  the agent wants to write %s (%d bytes):\n%s\n  Allow? [y/N] ",
				in.Path, len(in.Content), indent(truncate(in.Content, 800)))
		}
		ans, _ := readLine()
		return strings.EqualFold(ans, "y")
	}

	memInfo := "empty"
	if memSection != "" {
		memInfo = "loaded " + mem.Path
	}
	// Session persistence: saved to .agent/session.json after every turn, restored when started with -c.
	sessionPath := filepath.Join(root, ".agent", "session.json")
	sessionInfo := "new session (start with -c to resume the last one)"
	if *resume {
		n, err := a.LoadSession(sessionPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to resume session:", err)
			os.Exit(1)
		}
		sessionInfo = fmt.Sprintf("resumed the last session (%d messages)", n)
		if n == 0 {
			sessionInfo = "no previous session found; starting a new one"
		}
	}

	fmt.Printf("File assistant started\n  Workspace: %s\n  Model:     %s @ %s\n  Memory:    %s\n  Session:   %s\n  Context:   %d-token budget\n  Log:       %s\nType a task, or exit to quit.\n",
		root, model, baseURL, memInfo, sessionInfo, contextTokens, logPath)
	if *resume {
		printRecent(a.Transcript(), 6)
	}
	// Ctrl+C: while a task runs, cancel just that task; at the prompt, quit as before.
	// (The session is saved after every turn, so quitting at the prompt loses nothing.)
	var mu sync.Mutex
	var cancelTask context.CancelFunc
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	go func() {
		for range sigs {
			mu.Lock()
			cancel := cancelTask
			mu.Unlock()
			if cancel == nil {
				fmt.Println()
				os.Exit(0)
			}
			fmt.Print("\n  ⏹️  cancelling… (press Enter if a confirmation prompt is open)\n")
			cancel()
		}
	}()

	for {
		fmt.Print("\n> ")
		input, ok := readLine()
		if !ok || input == "exit" {
			return
		}
		if input == "" {
			continue
		}
		streamed.Reset()
		ctx, cancel := context.WithCancel(context.Background())
		mu.Lock()
		cancelTask = cancel
		mu.Unlock()
		reply, err := a.Run(ctx, input)
		mu.Lock()
		cancelTask = nil
		mu.Unlock()
		cancel()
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
		if err := a.SaveSession(sessionPath); err != nil {
			fmt.Println("failed to save session:", err)
		}
	}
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
	if p.input > 0 || p.output > 0 {
		cost := (float64(task.Input-task.Cached)*p.input + float64(task.Cached)*p.cached + float64(task.Output)*p.output) / 1e6
		line += fmt.Sprintf(" · ~$%.4f", cost)
	}
	return line + fmt.Sprintf(" · session: %s tokens", commas(session.Total()))
}

// commas formats 12345 as "12,345".
func commas(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// printPlan shows the agent's plan as a checklist each time it changes.
func printPlan(steps []agent.PlanStep) {
	fmt.Println("  📋 Plan")
	for _, s := range steps {
		mark := "⬜"
		switch s.Status {
		case "done":
			mark = "✅"
		case "in_progress":
			mark = "▶️ "
		}
		fmt.Printf("     %s %s\n", mark, s.Step)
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
