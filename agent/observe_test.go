package agent

import (
	"bufio"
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

// TestObservability runs a task with one tool call and checks the events and the usage totals.
func TestObservability(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "note.txt"), []byte("hi"), 0o644)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			io.WriteString(w, `{"id":"1","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[
				{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"note.txt\"}"}},
				{"id":"c2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"missing.txt\"}"}}]}}],
				"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"prompt_tokens_details":{"cached_tokens":0}}}`)
			return
		}
		io.WriteString(w, `{"id":"2","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"done"}}],
			"usage":{"prompt_tokens":150,"completion_tokens":5,"total_tokens":155,"prompt_tokens_details":{"cached_tokens":96}}}`)
	}))
	defer srv.Close()

	logPath := filepath.Join(t.TempDir(), "log.jsonl")
	logFn, closeLog, err := JSONLLogger(logPath)
	if err != nil {
		t.Fatal(err)
	}
	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
	a := New(client, "m", "sys", Workspace{Root: root}.Tools())
	a.Log = logFn

	if _, err := a.Run(context.Background(), "read the notes"); err != nil {
		t.Fatal(err)
	}
	closeLog()
	want := Usage{Calls: 2, Input: 250, Cached: 96, Output: 15}
	if a.TaskUsage != want || a.SessionUsage != want {
		t.Errorf("task=%+v session=%+v, want %+v", a.TaskUsage, a.SessionUsage, want)
	}

	// Read the log back: one JSON object per line, in order.
	f, _ := os.Open(logPath)
	defer f.Close()
	var events []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var ev map[string]any
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("bad log line %q: %v", sc.Text(), err)
		}
		events = append(events, ev)
	}
	var names []string
	for _, ev := range events {
		names = append(names, ev["event"].(string))
	}
	if got := strings.Join(names, ","); got != "task_start,model_call,tool_call,tool_call,model_call,task_end" {
		t.Fatalf("events = %s", got)
	}
	if ev := events[1]; ev["input_tokens"] != 100.0 || ev["tool_calls"].([]any)[0] != "read_file" {
		t.Errorf("model_call = %v", ev)
	}
	if ev := events[2]; ev["ok"] != true || ev["result_chars"] != 2.0 {
		t.Errorf("successful tool_call = %v", ev)
	}
	if ev := events[3]; ev["ok"] != false || ev["error"] == nil {
		t.Errorf("failed tool_call = %v", ev)
	}
	if ev := events[5]; ev["status"] != "done" || ev["model_calls"] != 2.0 || ev["cached_tokens"] != 96.0 {
		t.Errorf("task_end = %v", ev)
	}

	// The next task starts its own count; the session keeps adding up.
	calls = 1
	a.Log = nil
	a.Run(context.Background(), "again")
	if a.TaskUsage.Calls != 1 || a.SessionUsage.Calls != 3 {
		t.Errorf("task=%+v session=%+v", a.TaskUsage, a.SessionUsage)
	}
}
