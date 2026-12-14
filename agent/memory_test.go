package agent

import (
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
			out, err := tool.Run(raw)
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
	if out := runMem(t, m, "recall", map[string]string{}); out != "长期记忆为空" {
		t.Errorf("recall empty = %q", out)
	}

	runMem(t, m, "remember", map[string]string{"fact": "用户希望注释使用中文"})
	runMem(t, m, "remember", map[string]string{"fact": "项目使用\nGo 1.27"}) // 换行会被压成一行
	if out := runMem(t, m, "remember", map[string]string{"fact": "用户希望注释使用中文"}); !strings.Contains(out, "已经记住") {
		t.Errorf("duplicate remember = %q", out)
	}
	if out := runMem(t, m, "remember", map[string]string{"fact": strings.Repeat("长", maxFactRunes+1)}); !strings.HasPrefix(out, "ERR") {
		t.Errorf("too long fact should fail, got %q", out)
	}

	mem, _ := m.Load()
	if lines := strings.Split(mem, "\n"); len(lines) != 2 || !strings.HasSuffix(lines[1], "] 项目使用 Go 1.27") {
		t.Errorf("memory file = %q", mem)
	}
	if out := runMem(t, m, "recall", map[string]string{"query": "go"}); !strings.Contains(out, "Go 1.27") || strings.Contains(out, "注释") {
		t.Errorf("recall go = %q", out)
	}

	// 新会话：记忆出现在系统提示词里。
	if s, _ := m.PromptSection(); !strings.Contains(s, "<memory>") || !strings.Contains(s, "用户希望注释使用中文") {
		t.Errorf("prompt section = %q", s)
	}
}
