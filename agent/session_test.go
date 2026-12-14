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

	// 构造一段包含工具调用的历史：user → assistant(tool_calls) → tool → assistant。
	a := New(client, "m", "旧的系统提示词", nil)
	var toolCall openai.ChatCompletionMessage
	json.Unmarshal([]byte(`{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}`), &toolCall)
	a.messages = append(a.messages,
		openai.UserMessage("a.txt 里写了什么？"),
		toolCall.ToParam(),
		openai.ToolMessage("hello", "call_1"),
		openai.AssistantMessage("内容是 hello"),
	)
	if err := a.SaveSession(path); err != nil {
		t.Fatal(err)
	}

	// 新进程：用新的系统提示词创建 agent，再恢复会话。
	b := New(client, "m", "新的系统提示词", nil)
	n, err := b.LoadSession(path)
	if err != nil || n != 4 {
		t.Fatalf("LoadSession = %d, %v; want 4", n, err)
	}
	if got := *b.messages[0].GetContent().AsAny().(*string); got != "新的系统提示词" {
		t.Errorf("system prompt = %q, want the new one", got)
	}
	want, _ := json.Marshal(a.messages[1:])
	got, _ := json.Marshal(b.messages[1:])
	if string(got) != string(want) {
		t.Errorf("history not restored exactly:\n got %s\nwant %s", got, want)
	}

	// Transcript 把历史转成便于展示的条目。
	tr := b.Transcript()
	wantTr := []Entry{
		{"user", "a.txt 里写了什么？"},
		{"assistant", `🔧 read_file {"path":"a.txt"}`},
		{"tool", "hello"},
		{"assistant", "内容是 hello"},
	}
	if len(tr) != len(wantTr) {
		t.Fatalf("transcript = %v", tr)
	}
	for i := range tr {
		if tr[i] != wantTr[i] {
			t.Errorf("transcript[%d] = %v, want %v", i, tr[i], wantTr[i])
		}
	}

	// 没有会话文件时相当于新会话。
	c := New(client, "m", "s", nil)
	if n, err := c.LoadSession(filepath.Join(t.TempDir(), "none.json")); n != 0 || err != nil || len(c.messages) != 1 {
		t.Errorf("missing file: n=%d err=%v len=%d", n, err, len(c.messages))
	}
}
