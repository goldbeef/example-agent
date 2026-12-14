package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

// TestLoop 用一个假的 Chat Completions 服务验证完整循环：
// 第 1 次请求返回 read_file 工具调用，第 2 次请求检查工具结果已回传，然后返回最终回答。
func TestLoop(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "note.txt"), []byte("secret-42"), 0o644)

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []map[string]any `json:"messages"`
			Tools    []any            `json:"tools"`
		}
		json.Unmarshal(body, &req)
		if len(req.Tools) != 4 {
			t.Errorf("request %d: got %d tools, want 4", calls, len(req.Tools))
		}
		w.Header().Set("Content-Type", "application/json")
		switch calls {
		case 1:
			io.WriteString(w, `{"id":"1","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"note.txt\"}"}}]}}]}`)
		case 2:
			last := req.Messages[len(req.Messages)-1]
			if last["role"] != "tool" || last["tool_call_id"] != "call_1" || !strings.Contains(last["content"].(string), "secret-42") {
				t.Errorf("tool result not sent back correctly: %v", last)
			}
			io.WriteString(w, `{"id":"2","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"文件内容是 secret-42"}}]}`)
		default:
			t.Errorf("unexpected request %d", calls)
		}
	}))
	defer srv.Close()

	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
	a := New(client, "m", SystemPrompt, Workspace{Root: root}.Tools())
	var used []string
	a.OnToolCall = func(name string, _ json.RawMessage) { used = append(used, name) }

	reply, err := a.Run(context.Background(), "note.txt 里写了什么？")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "文件内容是 secret-42" || calls != 2 || len(used) != 1 || used[0] != "read_file" {
		t.Errorf("reply=%q calls=%d used=%v", reply, calls, used)
	}
	// 历史：system, user, assistant(tool_calls), tool, assistant
	if len(a.messages) != 5 {
		t.Errorf("history has %d messages, want 5", len(a.messages))
	}
}
