package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func run(t *testing.T, ws Workspace, name string, input any) (string, error) {
	t.Helper()
	raw, _ := json.Marshal(input)
	for _, tool := range ws.Tools() {
		if tool.Def.Name == name {
			return tool.Run(raw)
		}
	}
	t.Fatalf("no tool %s", name)
	return "", nil
}

func TestTools(t *testing.T) {
	ws := Workspace{Root: t.TempDir()}

	if _, err := run(t, ws, "write_file", map[string]string{"path": "src/hello.go", "content": "package main\n// TODO: greet\n"}); err != nil {
		t.Fatal(err)
	}
	if out, _ := run(t, ws, "list_files", map[string]string{}); out != "src/\n" {
		t.Errorf("list_files = %q", out)
	}
	if out, _ := run(t, ws, "read_file", map[string]string{"path": "src/hello.go"}); !strings.Contains(out, "TODO") {
		t.Errorf("read_file = %q", out)
	}
	if out, _ := run(t, ws, "search", map[string]string{"query": "TODO"}); out != filepath.Join("src", "hello.go")+":2: // TODO: greet" {
		t.Errorf("search = %q", out)
	}
	// 跳出工作区的路径会被限制在工作区内，不会读到外部文件。
	if _, err := run(t, ws, "read_file", map[string]string{"path": "../../etc/passwd"}); err == nil || !os.IsNotExist(err) {
		t.Errorf("escape read: err = %v, want not-exist inside workspace", err)
	}
	if _, err := run(t, ws, "read_file", map[string]string{"path": "src"}); err == nil {
		t.Error("reading a directory should fail")
	}
}
