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

// TestSymlinkEscape: symlinks inside the workspace must not lead the tools outside it.
func TestSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	root := filepath.Join(base, "ws")
	os.MkdirAll(outside, 0o755)
	os.MkdirAll(root, 0o755)
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("SECRET-123"), 0o644)
	os.WriteFile(filepath.Join(root, "real.txt"), []byte("inside"), 0o644)
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "leak.txt"))     // file link out
	os.Symlink(outside, filepath.Join(root, "linkdir"))                                   // directory link out
	os.Symlink(filepath.Join(outside, "notyet.txt"), filepath.Join(root, "dangling.txt")) // dangling link out
	os.Symlink(filepath.Join(root, "real.txt"), filepath.Join(root, "alias.txt"))         // link that stays inside
	ws := Workspace{Root: root}

	for _, c := range []struct {
		tool string
		in   map[string]string
	}{
		{"read_file", map[string]string{"path": "leak.txt"}},
		{"read_file", map[string]string{"path": "linkdir/secret.txt"}},
		{"list_files", map[string]string{"path": "linkdir"}},
		{"write_file", map[string]string{"path": "linkdir/planted.txt", "content": "x"}},
		{"write_file", map[string]string{"path": "dangling.txt", "content": "x"}},
		{"edit_file", map[string]string{"path": "leak.txt", "old_text": "SECRET", "new_text": "x"}},
		{"search", map[string]string{"query": "SECRET", "path": "linkdir"}},
	} {
		out, err := run(t, ws, c.tool, c.in)
		if err == nil {
			t.Errorf("%s %v: allowed, got %q", c.tool, c.in, out)
		}
	}
	for _, f := range []string{"planted.txt", "notyet.txt"} {
		if _, err := os.Stat(filepath.Join(outside, f)); err == nil {
			t.Errorf("%s was created outside the workspace", f)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(outside, "secret.txt")); string(data) != "SECRET-123" {
		t.Error("the outside file was modified")
	}
	// Searching the whole workspace skips the links instead of following them.
	if out, err := run(t, ws, "search", map[string]string{"query": "SECRET"}); err != nil || out != "no matching lines" {
		t.Errorf("search followed a link: %q %v", out, err)
	}

	// Links that stay inside still work, and new files in real directories can be created.
	if out, err := run(t, ws, "read_file", map[string]string{"path": "alias.txt"}); err != nil || out != "inside" {
		t.Errorf("inside link: %q %v", out, err)
	}
	if _, err := run(t, ws, "write_file", map[string]string{"path": "sub/dir/new.txt", "content": "ok"}); err != nil {
		t.Errorf("new file in new directory: %v", err)
	}

	// The workspace root may itself be reached through a symlink (like /tmp on macOS).
	linkedRoot := filepath.Join(base, "ws-link")
	os.Symlink(root, linkedRoot)
	lws := Workspace{Root: linkedRoot}
	if out, err := run(t, lws, "read_file", map[string]string{"path": "real.txt"}); err != nil || out != "inside" {
		t.Errorf("linked root read: %q %v", out, err)
	}
	if out, _ := run(t, lws, "search", map[string]string{"query": "inside"}); !strings.Contains(out, "real.txt") {
		t.Errorf("linked root search: %q", out)
	}
}
