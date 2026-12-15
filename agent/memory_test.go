package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func runMem(t *testing.T, m Memory, name string, input any) string {
	t.Helper()
	raw, _ := json.Marshal(input)
	for _, tool := range m.Tools() {
		if tool.Def.Name == name {
			out, err := tool.Run(context.Background(), raw)
			if err != nil {
				return "ERR " + err.Error()
			}
			return out
		}
	}
	t.Fatalf("no tool %s", name)
	return ""
}

func TestMemory(t *testing.T) {
	m := Memory{Path: filepath.Join(t.TempDir(), ".agent", "memory.md")}

	if s, _ := m.PromptSection(); s != "" {
		t.Errorf("empty memory should give empty prompt section, got %q", s)
	}
	if out := runMem(t, m, "recall", map[string]string{}); out != "long-term memory is empty" {
		t.Errorf("recall empty = %q", out)
	}

	runMem(t, m, "remember", map[string]string{"fact": "The user wants code comments in English"})
	runMem(t, m, "remember", map[string]string{"fact": "The project uses\nGo 1.27"}) // newlines collapse into one line
	if out := runMem(t, m, "remember", map[string]string{"fact": "The user wants code comments in English"}); !strings.Contains(out, "already saved") {
		t.Errorf("duplicate remember = %q", out)
	}
	if out := runMem(t, m, "remember", map[string]string{"fact": strings.Repeat("x", maxFactRunes+1)}); !strings.HasPrefix(out, "ERR") {
		t.Errorf("too long fact should fail, got %q", out)
	}

	mem, _ := m.Load()
	if lines := strings.Split(mem, "\n"); len(lines) != 2 || !strings.HasSuffix(lines[1], "] The project uses Go 1.27") {
		t.Errorf("memory file = %q", mem)
	}
	if out := runMem(t, m, "recall", map[string]string{"query": "go"}); !strings.Contains(out, "Go 1.27") || strings.Contains(out, "comments") {
		t.Errorf("recall go = %q", out)
	}

	// A new session: the memories appear in the system prompt.
	if s, _ := m.PromptSection(); !strings.Contains(s, "<memory>") || !strings.Contains(s, "The user wants code comments in English") {
		t.Errorf("prompt section = %q", s)
	}
}

// TestRememberNeedsConfirm: a saved fact reaches every future session, so the user must approve it.
func TestRememberNeedsConfirm(t *testing.T) {
	for _, tool := range (Memory{Path: "unused"}).Tools() {
		if want := tool.Def.Name == "remember"; tool.NeedsConfirm != want {
			t.Errorf("%s: NeedsConfirm = %v, want %v", tool.Def.Name, tool.NeedsConfirm, want)
		}
	}
}
