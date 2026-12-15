package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openai/openai-go/v3"
)

// TestAppendArchive: entries are appended one per line, read back intact, and the file is private.
func TestAppendArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions", "s.archive.jsonl")
	first := ArchiveEntry{Kind: "elide", Messages: []openai.ChatCompletionMessageParamUnion{openai.ToolMessage("file contents", "call_1")}}
	second := ArchiveEntry{Kind: "summarize", Summary: "short", Messages: []openai.ChatCompletionMessageParamUnion{
		openai.UserMessage("question 1"), openai.AssistantMessage("answer 1")}}
	for _, e := range []ArchiveEntry{first, second} {
		if err := AppendArchive(path, e); err != nil {
			t.Fatal(err)
		}
	}

	got, err := ReadArchive(path)
	if err != nil || len(got) != 2 {
		t.Fatalf("read %d entries, err %v", len(got), err)
	}
	if info := inspect(got[0].Messages[0]); got[0].Kind != "elide" || info.Role != "tool" || info.Text != "file contents" || info.ToolCallID != "call_1" {
		t.Errorf("first entry = %+v", info)
	}
	if got[1].Summary != "short" || roles(got[1].Messages) != "user,assistant" {
		t.Errorf("second entry: summary=%q roles=%s", got[1].Summary, roles(got[1].Messages))
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", st.Mode().Perm())
	}
}
