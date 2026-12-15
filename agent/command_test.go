package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runCmd(t *testing.T, ctx context.Context, ws Workspace, in CommandInput) (string, error) {
	t.Helper()
	raw, _ := json.Marshal(in)
	return ws.runCommand(ctx, raw)
}

func TestRunCommand(t *testing.T) {
	ws := Workspace{Root: t.TempDir()}
	os.WriteFile(filepath.Join(ws.Root, "hello.txt"), []byte("hi"), 0o644)
	bg := context.Background()

	// Runs in the workspace root; stdout and stderr are combined.
	out, err := runCmd(t, bg, ws, CommandInput{Command: "cat hello.txt; echo oops >&2"})
	if err != nil || out != "exit code 0\nhioops\n" {
		t.Errorf("out=%q err=%v", out, err)
	}
	// A failing command is a normal result with its exit code, not a tool error.
	out, err = runCmd(t, bg, ws, CommandInput{Command: "echo failing; exit 3"})
	if err != nil || out != "exit code 3\nfailing\n" {
		t.Errorf("out=%q err=%v", out, err)
	}
	// API keys are not passed to commands.
	t.Setenv("LLM_API_KEY", "sk-should-not-leak")
	t.Setenv("OTHER_VAR", "visible")
	out, _ = runCmd(t, bg, ws, CommandInput{Command: "env"})
	if strings.Contains(out, "sk-should-not-leak") || !strings.Contains(out, "OTHER_VAR=visible") {
		t.Errorf("environment not cleaned: %.200s", out)
	}
	// No stdin: a command waiting for input sees end-of-input instead of hanging.
	if out, err := runCmd(t, bg, ws, CommandInput{Command: "cat; echo done"}); err != nil || !strings.HasSuffix(out, "done\n") {
		t.Errorf("stdin: out=%q err=%v", out, err)
	}
	if _, err := runCmd(t, bg, ws, CommandInput{Command: "  "}); err == nil {
		t.Error("an empty command should fail")
	}
}

// TestRunCommandStops: a timeout or a cancel kills the command, including child processes.
func TestRunCommandStops(t *testing.T) {
	ws := Workspace{Root: t.TempDir()}

	start := time.Now()
	_, err := runCmd(t, context.Background(), ws, CommandInput{Command: "echo started; sleep 30", TimeoutSeconds: 1})
	if err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "started") {
		t.Errorf("timeout: err = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("timeout took %v", d)
	}

	// The sleep runs in a child shell; cancelling must still return quickly.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	start = time.Now()
	_, err = runCmd(t, ctx, ws, CommandInput{Command: "sh -c 'sleep 30'; echo never"})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("cancel: err = %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("cancel took %v; child process not killed?", d)
	}
}

func TestClip(t *testing.T) {
	long := strings.Repeat("a", outputHead) + strings.Repeat("m", 5000) + strings.Repeat("z", outputTail)
	got := clip(long)
	if !strings.HasPrefix(got, strings.Repeat("a", outputHead)+"\n… (5000 characters omitted) …\n") ||
		!strings.HasSuffix(got, strings.Repeat("z", outputTail)) {
		t.Errorf("clip kept the wrong parts: %d chars", len(got))
	}
	if clip("short") != "short" {
		t.Error("short output should be unchanged")
	}
}
