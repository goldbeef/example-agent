package agent

import (
	"context"
	"encoding/json"
	"os"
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

// TestRememberNeedsConfirm: saving or removing a fact changes every future session, so the user must approve it.
func TestRememberNeedsConfirm(t *testing.T) {
	for _, tool := range (Memory{Path: "unused"}).Tools() {
		if want := tool.Def.Name == "remember" || tool.Def.Name == "forget"; tool.NeedsConfirm != want {
			t.Errorf("%s: NeedsConfirm = %v, want %v", tool.Def.Name, tool.NeedsConfirm, want)
		}
	}
}

func TestForget(t *testing.T) {
	m := Memory{Path: filepath.Join(t.TempDir(), "memory.md")}
	os.WriteFile(m.Path, []byte("- [2026-12-01] The user prefers tabs\n- [2026-12-02] Release branch is stable-v2\n- [2026-12-03] Tests use table-driven style\n"), 0o644)
	forget := func(text string) (string, error) {
		raw, _ := json.Marshal(map[string]string{"text": text})
		return m.forget(context.Background(), raw)
	}

	// Several matches: nothing removed, matches listed.
	_, err := forget("2026-12")
	if err == nil || !strings.Contains(err.Error(), "3 entries match") || !strings.Contains(err.Error(), "stable-v2") {
		t.Errorf("ambiguous: err = %v", err)
	}
	if hits, _ := m.Matches(""); hits != nil {
		t.Errorf("empty text should match nothing, got %v", hits)
	}
	// Exactly one match (case-insensitive): that line goes, the rest stay in order.
	out, err := forget("PREFERS TABS")
	if err != nil || out != "removed: - [2026-12-01] The user prefers tabs" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	data, _ := os.ReadFile(m.Path)
	if string(data) != "- [2026-12-02] Release branch is stable-v2\n- [2026-12-03] Tests use table-driven style\n" {
		t.Errorf("memory after forget = %q", data)
	}
	if out, _ := forget("tabs"); out != "no memory entry contains that text; nothing removed" {
		t.Errorf("no match: %q", out)
	}
	if _, err := forget("  "); err == nil {
		t.Error("empty text should fail")
	}
	// Removing the last entries leaves an empty file, and the prompt section disappears.
	forget("stable-v2")
	forget("table-driven")
	if sec, _ := m.PromptSection(); sec != "" {
		t.Errorf("prompt section after forgetting everything = %q", sec)
	}
}

func TestMemoryStats(t *testing.T) {
	m := Memory{Path: filepath.Join(t.TempDir(), "memory.md")}
	if n, tok, err := m.Stats(); n != 0 || tok != 0 || err != nil {
		t.Errorf("missing file: %d entries, %d tokens, %v", n, tok, err)
	}
	line := "- [2026-12-01] " + strings.Repeat("x", 45) + "\n" // 61 bytes per line
	os.WriteFile(m.Path, []byte(strings.Repeat(line, 10)), 0o644)
	n, tok, err := m.Stats()
	// 10 lines, trailing newline trimmed: 609 bytes / 3 = 203 tokens
	if n != 10 || tok != 203 || err != nil {
		t.Errorf("got %d entries, %d tokens, %v; want 10, 203", n, tok, err)
	}
}
