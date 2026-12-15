package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// run_command lets the agent run shell commands (go test, ls, git status…) to check its own work.
// It is the riskiest tool: a command can do anything the user can. So every call is confirmed by
// the user, API keys are removed from its environment, and it has a timeout. See docs/implementation.md.

const (
	defaultCommandTimeout = 60 * time.Second
	maxCommandTimeout     = 600 * time.Second
	outputHead            = 2000 // characters kept from the start of long output
	outputTail            = 8000 // and from the end, where errors and summaries usually are
)

// secretEnv are environment variables never passed to commands, so `env` cannot leak them.
var secretEnv = []string{"LLM_API_KEY", "OPENAI_API_KEY"}

// CommandInput is the run_command arguments (exported so the CLI can show it for confirmation).
type CommandInput struct {
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

func (w Workspace) commandTool() Tool {
	return Tool{
		Def: tool("run_command",
			"Run a shell command (sh -c) in the workspace root and return its exit code and combined stdout/stderr. "+
				"Use it to build, run tests and check your changes, e.g. `go test ./...`. Each call starts in the workspace root (use `cd dir && …`). "+
				"There is no stdin, so interactive commands will not work. The user confirms every command; if they reject one, do not retry it.",
			schema(map[string]any{
				"command":         str("The shell command to run"),
				"timeout_seconds": map[string]any{"type": "integer", "description": "Optional timeout in seconds (default 60, max 600)"},
			}, "command")),
		Run:          w.runCommand,
		NeedsConfirm: true,
	}
}

func (w Workspace) runCommand(ctx context.Context, raw json.RawMessage) (string, error) {
	in, err := decode[CommandInput](raw)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(in.Command) == "" {
		return "", errors.New("command must not be empty")
	}
	timeout := defaultCommandTimeout
	if in.TimeoutSeconds > 0 {
		timeout = min(time.Duration(in.TimeoutSeconds)*time.Second, maxCommandTimeout)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", in.Command)
	cmd.Dir = w.Root
	cmd.Env = cleanEnv(os.Environ())
	cmd.Stdin = nil // no input: interactive commands see end-of-input instead of hanging
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	// Run in its own process group, and on cancel/timeout kill the whole group,
	// so child processes (e.g. the test binary `go test` starts) die too.
	killGroup(cmd)
	cmd.WaitDelay = 2 * time.Second // don't wait forever for pipes held by stray children

	err = cmd.Run()
	text := clip(out.String())
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", fmt.Errorf("command timed out after %v; output so far:\n%s", timeout, text)
	case ctx.Err() != nil:
		return "", errors.New("command cancelled by the user")
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return "", fmt.Errorf("could not run command: %w", err)
	}
	// A non-zero exit code is a normal result: the model should read the failure and fix it.
	if text == "" {
		text = "(no output)"
	}
	return fmt.Sprintf("exit code %d\n%s", cmd.ProcessState.ExitCode(), text), nil
}

// cleanEnv returns env without the API key variables.
func cleanEnv(env []string) []string {
	var out []string
outer:
	for _, kv := range env {
		for _, name := range secretEnv {
			if strings.HasPrefix(kv, name+"=") {
				continue outer
			}
		}
		out = append(out, kv)
	}
	return out
}

// clip shortens long output to its first outputHead and last outputTail characters.
func clip(s string) string {
	r := []rune(s)
	if len(r) <= outputHead+outputTail {
		return s
	}
	return fmt.Sprintf("%s\n… (%d characters omitted) …\n%s",
		string(r[:outputHead]), len(r)-outputHead-outputTail, string(r[len(r)-outputTail:]))
}
