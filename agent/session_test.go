package agent

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

func TestSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".agent", "session.json")
	client := openai.NewClient(option.WithAPIKey("test"))

	// Build a history with a tool call: user → assistant(tool_calls) → tool → assistant.
	a := New(client, "m", "old system prompt", nil)
	var toolCall openai.ChatCompletionMessage
	json.Unmarshal([]byte(`{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}`), &toolCall)
	a.messages = append(a.messages,
		openai.UserMessage("What does a.txt say?"),
		toolCall.ToParam(),
		openai.ToolMessage("hello", "call_1"),
		openai.AssistantMessage("It says hello"),
	)
	if err := a.SaveSession(path); err != nil {
		t.Fatal(err)
	}

	// A new process: create an agent with a new system prompt, then resume the session.
	b := New(client, "m", "new system prompt", nil)
	n, err := b.LoadSession(path)
	if err != nil || n != 4 {
		t.Fatalf("LoadSession = %d, %v; want 4", n, err)
	}
	if got := *b.messages[0].GetContent().AsAny().(*string); got != "new system prompt" {
		t.Errorf("system prompt = %q, want the new one", got)
	}
	want, _ := json.Marshal(a.messages[1:])
	got, _ := json.Marshal(b.messages[1:])
	if string(got) != string(want) {
		t.Errorf("history not restored exactly:\n got %s\nwant %s", got, want)
	}

	// Transcript turns the history into displayable entries.
	tr := b.Transcript()
	wantTr := []Entry{
		{"user", "What does a.txt say?"},
		{"assistant", `🔧 read_file {"path":"a.txt"}`},
		{"tool", "hello"},
		{"assistant", "It says hello"},
	}
	if len(tr) != len(wantTr) {
		t.Fatalf("transcript = %v", tr)
	}
	for i := range tr {
		if tr[i] != wantTr[i] {
			t.Errorf("transcript[%d] = %v, want %v", i, tr[i], wantTr[i])
		}
	}

	// No session file means a new session.
	c := New(client, "m", "s", nil)
	if n, err := c.LoadSession(filepath.Join(t.TempDir(), "none.json")); n != 0 || err != nil || len(c.messages) != 1 {
		t.Errorf("missing file: n=%d err=%v len=%d", n, err, len(c.messages))
	}
}
