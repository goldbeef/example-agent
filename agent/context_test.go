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
	if !a.elideToolResults() {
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
