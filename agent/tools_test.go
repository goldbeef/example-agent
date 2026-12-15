package agent

import (
	"context"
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
			return tool.Run(context.Background(), raw)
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
	// A path that tries to escape is clamped inside the workspace, so no outside file is read.
	if _, err := run(t, ws, "read_file", map[string]string{"path": "../../etc/passwd"}); err == nil || !os.IsNotExist(err) {
		t.Errorf("escape read: err = %v, want not-exist inside workspace", err)
	}
	if _, err := run(t, ws, "read_file", map[string]string{"path": "src"}); err == nil {
		t.Error("reading a directory should fail")
	}
}

func TestEditFile(t *testing.T) {
	ws := Workspace{Root: t.TempDir()}
	p := filepath.Join(ws.Root, "main.go")
	os.WriteFile(p, []byte("package main\n\nfunc a() {}\n\nfunc b() {}\n\nfunc a2() {}\n"), 0o600)
	edit := func(old, new string) (string, error) {
		return run(t, ws, "edit_file", map[string]string{"path": "main.go", "old_text": old, "new_text": new})
	}

	out, err := edit("func b() {}\n", "func b() {\n\tprintln(\"b\")\n}\n")
	if err != nil || out != "edited main.go (replaced 1 lines with 3 lines)" {
		t.Fatalf("edit: out=%q err=%v", out, err)
	}
	data, _ := os.ReadFile(p)
	if want := "package main\n\nfunc a() {}\n\nfunc b() {\n\tprintln(\"b\")\n}\n\nfunc a2() {}\n"; string(data) != want {
		t.Errorf("content = %q", data)
	}
	if info, _ := os.Stat(p); info.Mode().Perm() != 0o600 {
		t.Errorf("permissions changed to %v", info.Mode().Perm())
	}

	// Each failure must leave the file untouched and tell the model what to do.
	for _, c := range []struct{ old, wantErr string }{
		{"func c() {}", "not found"},
		{"func a", "appears 2 times"},
		{"", "must not be empty"},
	} {
		if _, err := edit(c.old, "x"); err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("old_text %q: err = %v, want %q", c.old, err, c.wantErr)
		}
	}
	if after, _ := os.ReadFile(p); string(after) != string(data) {
		t.Error("a failed edit changed the file")
	}

	// An empty new_text deletes the text.
	if _, err := edit("\nfunc a2() {}\n", ""); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(p); strings.Contains(string(data), "a2") {
		t.Errorf("delete failed: %q", data)
	}
	if _, err := run(t, ws, "edit_file", map[string]string{"path": "missing.go", "old_text": "x", "new_text": "y"}); err == nil {
		t.Error("editing a missing file should fail")
	}
}
