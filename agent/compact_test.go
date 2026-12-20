package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

// TestCompactForced: /compact works far below the budget and passes the user's focus to the summarizer.
func TestCompactForced(t *testing.T) {
	var system string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		var req struct{ Messages []map[string]any }
		json.Unmarshal(body, &req)
		system, _ = req.Messages[0]["content"].(string)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"s","object":"chat.completion","created":0,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"summary"}}]}`)
	}))
	defer srv.Close()

	a := New(openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test")), "m", "sys", nil)
	a.ContextLimit = 1_000_000 // far from the automatic threshold
	a.messages = append(a.messages, history(t, 5)...)
	var archived []string
	a.Archive = func(e ArchiveEntry) error { archived = append(archived, e.Kind); return nil }

	r, err := a.Compact(context.Background(), "the list of failing tests")
	if err != nil || !r.Elided || r.Summarized != 11 || r.After >= r.Before {
		t.Fatalf("Compact = %+v, err=%v", r, err)
	}
	if !strings.Contains(system, "Write the summary in the same language as the transcript.\n") {
		t.Errorf("the summarizer must be told to keep the transcript's language: %q", system)
	}
	if calls != 1 || !strings.Contains(system, "asked to keep the following, wherever these messages mention it: the list of failing tests\n") {
		t.Errorf("calls=%d, summarizer prompt ends %q", calls, system[max(0, len(system)-80):])
	}
	// system, summary, then the last 2 turns (4 messages each).
	if got := roles(a.messages); got != "system,user"+strings.Repeat(",user,assistant,tool,assistant", 2) {
		t.Errorf("history = %s", got)
	}
	if strings.Join(archived, ",") != "elide,summarize" {
		t.Errorf("archived %v", archived)
	}

	// Again: the summary plus 2 turns leave nothing to do, and no model call is made.
	r, err = a.Compact(context.Background(), "")
	if r.Elided || r.Summarized != 0 || err != nil || calls != 1 {
		t.Errorf("second Compact: %+v err=%v calls=%d", r, err, calls)
	}
}

func TestReset(t *testing.T) {
	a := New(openai.NewClient(), "m", "sys", nil)
	a.messages = append(a.messages, history(t, 2)...)
	a.SessionUsage, a.lastPromptTokens = Usage{Calls: 3, Input: 100}, 50
	a.Reset()
	if a.Messages() != 0 || a.SessionUsage.Calls != 0 || a.lastPromptTokens != 0 || inspect(a.messages[0]).Text != "sys" {
		t.Errorf("after Reset: %d messages, usage %+v, system %q", a.Messages(), a.SessionUsage, inspect(a.messages[0]).Text)
	}
	if a.ContextTokens() != a.SystemTokens() {
		t.Errorf("an empty history is just the system prompt: %d vs %d", a.ContextTokens(), a.SystemTokens())
	}
}
