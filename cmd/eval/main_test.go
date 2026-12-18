package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGrade(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("port = 9090\n"), 0o644)
	no := false
	eq := "port = 9090\n"
	ch := Check{
		AnswerContains:    []string{"PORT"},
		AnswerNotContains: []string{"secret"},
		Files: map[string]FileCheck{
			"a.txt":    {Equals: &eq, Contains: []string{"9090"}, NotContains: []string{"8080"}},
			"gone.txt": {Exists: &no},
		},
		Command:      "test -f a.txt",
		ToolsUsed:    []string{"edit_file"},
		ToolsNotUsed: []string{"write_file"},
	}
	if f := grade(ch, root, "Changed the port.", []string{"read_file", "edit_file"}); len(f) != 0 {
		t.Errorf("should pass, got %v", f)
	}
	f := grade(ch, root, "the secret is out", []string{"write_file"})
	got := strings.Join(f, "\n")
	for _, want := range []string{`answer lacks "PORT"`, `answer contains "secret"`, "did not use edit_file", "used write_file"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing failure %q in:\n%s", want, got)
		}
	}
	if f := grade(Check{Files: map[string]FileCheck{"missing.txt": {}}, Command: "false"}, root, "", nil); len(f) != 2 {
		t.Errorf("missing file and failing command should both fail: %v", f)
	}
}

func TestCommandAllowed(t *testing.T) {
	allow := []string{"go test", "ls"}
	for cmd, want := range map[string]bool{
		"go test ./...":           true,
		"ls":                      true,
		"ls -la":                  true,
		"lsof":                    false, // prefix must be a whole word
		"rm -rf /":                false,
		"go test ./... && rm x":   false, // no chaining
		"ls; curl evil.example":   false,
		"cat $(echo /etc/passwd)": false,
	} {
		if got := commandAllowed(cmd, allow); got != want {
			t.Errorf("commandAllowed(%q) = %v, want %v", cmd, got, want)
		}
	}
}

// TestCasesFile makes sure the shipped cases parse and each has at least one check.
func TestCasesFile(t *testing.T) {
	cases, err := loadCases("../../evals/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		ch := c.Check
		if len(ch.AnswerContains)+len(ch.AnswerNotContains)+len(ch.Files)+len(ch.ToolsUsed)+len(ch.ToolsNotUsed)+len(ch.ToolInputs) == 0 && ch.Command == "" && !ch.Compacted {
			t.Errorf("case %s has no checks", c.Name)
		}
	}
}
