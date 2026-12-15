package agent

import (
	"context"
	"encoding/json"
	"errors"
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

// TestCancelBetweenTools: the model asks for two tool calls and the user cancels after the first.
// The history must keep the first result, mark the second as cancelled, end with the interrupt note,
// and the next task must still work.
func TestCancelBetweenTools(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("A"), 0o644)
	calls := 0
	var secondRoles string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			io.WriteString(w, `{"id":"1","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[
				{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}},
				{"id":"c2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		secondRoles = string(body)
		io.WriteString(w, `{"id":"2","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()

	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
	a := New(client, "m", "sys", Workspace{Root: root}.Tools())
	ctx, cancel := context.WithCancel(context.Background())
	a.OnToolCall = func(string, json.RawMessage) { cancel() } // the user presses Ctrl+C during the first tool call

	_, err := a.Run(ctx, "read a.txt twice")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := roles(a.messages); got != "system,user,assistant,tool,tool,assistant" {
		t.Fatalf("history = %s", got)
	}
	if inspect(a.messages[3]).Text != "A" || inspect(a.messages[4]).Text != "cancelled by the user" ||
		inspect(a.messages[5]).Text != interruptedNote {
		t.Errorf("unexpected repaired history: %q / %q / %q",
			inspect(a.messages[3]).Text, inspect(a.messages[4]).Text, inspect(a.messages[5]).Text)
	}

	// The next task sends the repaired history and works normally.
	a.OnToolCall = nil
	if reply, err := a.Run(context.Background(), "go on"); err != nil || reply != "ok" {
		t.Fatalf("next task: reply=%q err=%v", reply, err)
	}
	if !strings.Contains(secondRoles, `"tool_call_id":"c2"`) || !strings.Contains(secondRoles, "Interrupted by the user") {
		t.Errorf("repaired history not sent: %.300s", secondRoles)
	}
}

// TestCancelDuringStream: the user cancels while a reply is streaming. Run must return promptly,
// drop the partial reply and end the history with the interrupt note.
func TestCancelDuringStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Once upon"},"finish_reason":null}]}`+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // a long reply that never finishes on its own
	}))
	defer srv.Close()

	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	a := New(client, "m", "sys", nil)
	ctx, cancel := context.WithCancel(context.Background())
	a.OnText = func(string) { cancel() } // Ctrl+C as soon as text appears

	_, err := a.Run(ctx, "tell me a long story")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := roles(a.messages); got != "system,user,assistant" || inspect(a.messages[2]).Text != interruptedNote {
		t.Errorf("history = %s, last = %q", got, inspect(a.messages[len(a.messages)-1]).Text)
	}
}
