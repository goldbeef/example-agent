package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

// history builds a conversation of n turns. Each turn: user, assistant tool call, long tool output, assistant answer.
func history(t *testing.T, n int) []openai.ChatCompletionMessageParamUnion {
	t.Helper()
	var raw []map[string]any
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("call_%d", i)
		raw = append(raw,
			map[string]any{"role": "user", "content": fmt.Sprintf("question %d", i)},
			map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": "read_file", "arguments": `{"path":"f.txt"}`},
			}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": strings.Repeat("x", 3000)},
			map[string]any{"role": "assistant", "content": fmt.Sprintf("answer %d", i)},
		)
	}
	data, _ := json.Marshal(raw)
	var msgs []openai.ChatCompletionMessageParamUnion
	if err := json.Unmarshal(data, &msgs); err != nil {
		t.Fatal(err)
	}
	return msgs
}

func roles(msgs []openai.ChatCompletionMessageParamUnion) string {
	var r []string
	for _, m := range msgs {
		r = append(r, inspect(m).Role)
	}
	return strings.Join(r, ",")
}

func TestElideToolResults(t *testing.T) {
	a := New(openai.NewClient(), "m", "sys", nil)
	a.messages = append(a.messages, history(t, 5)...)
	if len(a.elideToolResults()) == 0 {
		t.Fatal("expected old tool outputs to be elided")
	}
	var elided, kept int
	for _, m := range a.messages {
		info := inspect(m)
		if info.Role != "tool" {
			continue
		}
		if info.ToolCallID == "" {
			t.Error("tool_call_id lost")
		}
		if info.Text == elidedText {
			elided++
		} else {
			kept++
		}
	}
	if elided != 2 || kept != keepToolResults {
		t.Errorf("elided=%d kept=%d, want 2 and %d", elided, kept, keepToolResults)
	}
}

// TestRunCompacts runs a task with a tiny budget: the agent must summarize the old turns first,
// then send the summary plus the recent turns, with every tool call still next to its result.
func TestRunCompacts(t *testing.T) {
	var summarized bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []map[string]any `json:"messages"`
			Tools    []any            `json:"tools"`
		}
		json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		if len(req.Tools) == 0 { // the summarize request carries no tools
			summarized = true
			text := req.Messages[1]["content"].(string)
			if !strings.Contains(text, "question 1") || strings.Contains(text, "question 5") {
				t.Errorf("summarizer got the wrong messages: %.200s", text)
			}
			io.WriteString(w, `{"id":"s","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"The user asked questions 1-4."}}]}`)
			return
		}
		// The main request: system, summary, the last full turn, then the new question.
		var got []string
		for _, m := range req.Messages {
			got = append(got, m["role"].(string))
		}
		want := "system,user,user,assistant,tool,assistant,user"
		if strings.Join(got, ",") != want {
			t.Errorf("roles sent = %s, want %s", strings.Join(got, ","), want)
		}
		if c, _ := req.Messages[1]["content"].(string); !strings.HasPrefix(c, summaryPrefix) {
			t.Errorf("second message is not the summary: %.100s", c)
		}
		io.WriteString(w, `{"id":"1","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":123,"completion_tokens":1,"total_tokens":124}}`)
	}))
	defer srv.Close()

	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
	a := New(client, "m", "sys", Workspace{Root: t.TempDir()}.Tools())
	a.messages = append(a.messages, history(t, 4)...)
	a.ContextLimit = 1000
	var notes []string
	a.OnCompact = func(n string) { notes = append(notes, n) }
	var archived []ArchiveEntry
	a.Archive = func(e ArchiveEntry) error { archived = append(archived, e); return nil }

	reply, err := a.Run(context.Background(), "question 5")
	if err != nil || reply != "done" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
	if !summarized || len(notes) == 0 {
		t.Errorf("summarized=%v notes=%v", summarized, notes)
	}
	if got := roles(a.messages); got != "system,user,user,assistant,tool,assistant,user,assistant" {
		t.Errorf("history after run = %s", got)
	}
	if a.lastPromptTokens != 123 {
		t.Errorf("lastPromptTokens = %d, want the usage reported by the API", a.lastPromptTokens)
	}

	// Both steps were archived with the full originals, before they were replaced.
	if len(archived) != 2 || archived[0].Kind != "elide" || archived[1].Kind != "summarize" {
		t.Fatalf("archived = %+v, want elide then summarize", archived)
	}
	if e := archived[0]; len(e.Messages) != 1 || inspect(e.Messages[0]).Text != strings.Repeat("x", 3000) {
		t.Errorf("elide archive does not hold the original tool output")
	}
	if e := archived[1]; e.Summary != "The user asked questions 1-4." || roles(e.Messages) !=
		"user,assistant,tool,assistant,user,assistant,tool,assistant,user,assistant,tool,assistant" {
		t.Errorf("summarize archive: summary=%q roles=%s", e.Summary, roles(e.Messages))
	}
	if e := archived[1]; inspect(e.Messages[0]).Text != "question 1" || e.Time.IsZero() {
		t.Errorf("summarize archive should start at question 1 and carry a time")
	}
}

// TestArchiveFailureDoesNotBlock: a failing archive is reported, and compaction still happens.
func TestArchiveFailureDoesNotBlock(t *testing.T) {
	a := New(openai.NewClient(), "m", "sys", nil)
	a.messages = append(a.messages, history(t, 5)...)
	a.ContextLimit = 6000 // eliding is enough, so no summary request is made
	var notes []string
	a.OnCompact = func(n string) { notes = append(notes, n) }
	a.Archive = func(ArchiveEntry) error { return fmt.Errorf("disk full") }

	a.compact(context.Background())
	if !strings.Contains(strings.Join(notes, "|"), "archiving failed") {
		t.Errorf("notes = %v, want an archiving failure", notes)
	}
	if strings.Contains(strings.Join(notes, "|"), "summarizing") {
		t.Errorf("a summary was attempted; the budget should make eliding enough: %v", notes)
	}
	if !strings.Contains(roughJSON(a.messages), elidedText) {
		t.Error("compaction did not happen")
	}
}

func roughJSON(msgs []openai.ChatCompletionMessageParamUnion) string {
	data, _ := json.Marshal(msgs)
	return string(data)
}

// TestNoCompactUnderBudget: with a large budget nothing changes and no extra request is made.
func TestNoCompactUnderBudget(t *testing.T) {
	a := New(openai.NewClient(), "m", "sys", nil)
	a.messages = append(a.messages, history(t, 3)...)
	a.ContextLimit = 1_000_000
	before := roles(a.messages)
	if n := a.compact(context.Background()); n != 0 || roles(a.messages) != before {
		t.Errorf("compacted under budget: removed %d", n)
	}
}

// TestSummaryIsNotATurn: an earlier summary alone is never summarized again; it is redone only
// together with at least one real turn.
func TestSummaryIsNotATurn(t *testing.T) {
	var calls int
	var lastInput string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		var req struct{ Messages []map[string]any }
		json.Unmarshal(body, &req)
		lastInput, _ = req.Messages[1]["content"].(string)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"s","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"new summary"}}]}`)
	}))
	defer srv.Close()
	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"))

	withSummary := func(turns int) *Agent {
		a := New(client, "m", "sys", nil)
		a.messages = append(a.messages, openai.UserMessage(summaryPrefix+"old summary"))
		a.messages = append(a.messages, history(t, turns)...)
		return a
	}

	// system, summary, 2 turns: only the summary is older than the last 2 turns, so nothing to do.
	a := withSummary(2)
	if n, err := a.summarize(context.Background(), ""); n != 0 || err != nil || calls != 0 {
		t.Fatalf("re-summarized a lone summary: removed=%d err=%v calls=%d", n, err, calls)
	}

	// system, summary, 3 turns: the old summary is summarized together with turn 1.
	a = withSummary(3)
	n, err := a.summarize(context.Background(), "")
	if err != nil || calls != 1 || n != 4 { // summary + 4 messages of turn 1 → 1 new summary
		t.Fatalf("removed=%d err=%v calls=%d", n, err, calls)
	}
	if !strings.Contains(lastInput, "old summary") || !strings.Contains(lastInput, "question 1") || strings.Contains(lastInput, "question 2") {
		t.Errorf("summarizer input = %.200s", lastInput)
	}
	if got := roles(a.messages); got != "system,user,user,assistant,tool,assistant,user,assistant,tool,assistant" {
		t.Errorf("history = %s", got)
	}
}
