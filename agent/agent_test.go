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

// TestLoop checks the full loop against a fake Chat Completions server:
// request 1 returns a read_file tool call; request 2 checks the tool result was sent back, then returns the final answer.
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
		if len(req.Tools) != 5 {
			t.Errorf("request %d: got %d tools, want 5", calls, len(req.Tools))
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
			io.WriteString(w, `{"id":"2","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"The file says secret-42"}}]}`)
		default:
			t.Errorf("unexpected request %d", calls)
		}
	}))
	defer srv.Close()

	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
	a := New(client, "m", SystemPrompt, Workspace{Root: root}.Tools())
	var used []string
	a.OnToolCall = func(name string, _ json.RawMessage) { used = append(used, name) }

	reply, err := a.Run(context.Background(), "What does note.txt say?")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "The file says secret-42" || calls != 2 || len(used) != 1 || used[0] != "read_file" {
		t.Errorf("reply=%q calls=%d used=%v", reply, calls, used)
	}
	// history: system, user, assistant(tool_calls), tool, assistant
	if len(a.messages) != 5 {
		t.Errorf("history has %d messages, want 5", len(a.messages))
	}
}

// TestLoopStreaming runs the same task with streaming on. The fake server sends SSE chunks:
// request 1 splits a read_file tool call's arguments across chunks; request 2 streams the answer in pieces.
func TestLoopStreaming(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "note.txt"), []byte("secret-42"), 0o644)

	chunk := func(delta string, finish string) string {
		fin := "null"
		if finish != "" {
			fin = `"` + finish + `"`
		}
		return `data: {"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + fin + `}]}` + "\n\n"
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"stream":true`) {
			t.Errorf("request %d is not a streaming request", calls)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch calls {
		case 1:
			io.WriteString(w, chunk(`{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":""}}]}`, ""))
			io.WriteString(w, chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":"}}]}`, ""))
			io.WriteString(w, chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"\"note.txt\"}"}}]}`, ""))
			io.WriteString(w, chunk(`{}`, "tool_calls"))
		case 2:
			if !strings.Contains(string(body), "secret-42") {
				t.Error("tool result not sent back")
			}
			io.WriteString(w, chunk(`{"role":"assistant","content":"The file "}`, ""))
			io.WriteString(w, chunk(`{"content":"says secret-42"}`, ""))
			io.WriteString(w, chunk(`{}`, "stop"))
			io.WriteString(w, `data: {"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[],"usage":{"prompt_tokens":77,"completion_tokens":5,"total_tokens":82}}`+"\n\n")
		default:
			t.Errorf("unexpected request %d", calls)
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
	a := New(client, "m", SystemPrompt, Workspace{Root: root}.Tools())
	var pieces []string
	a.OnText = func(d string) { pieces = append(pieces, d) }

	reply, err := a.Run(context.Background(), "What does note.txt say?")
	if err != nil {
		t.Fatal(err)
	}
	if reply != "The file says secret-42" || calls != 2 {
		t.Errorf("reply=%q calls=%d", reply, calls)
	}
	if strings.Join(pieces, "|") != "The file |says secret-42" {
		t.Errorf("streamed pieces = %q", pieces)
	}
	if a.lastPromptTokens != 77 {
		t.Errorf("lastPromptTokens = %d, want 77 from the usage chunk", a.lastPromptTokens)
	}
}
