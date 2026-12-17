package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/peterh/liner"
)

// Reading what the user types. On a terminal, peterh/liner gives line editing by character (so
// Backspace removes a whole Chinese character, not one byte of it), cursor keys and history.
// Otherwise (pipes, scripts) lines are read plainly, as before. See "Line editing" in docs/implementation.md.

// errAborted is returned when the user presses Ctrl+C at a prompt.
var errAborted = errors.New("aborted at the prompt")

// console reads one line after showing prompt. It returns io.EOF at the end of input (Ctrl+D) and
// errAborted for Ctrl+C. history adds the line to the ↑/↓ history (tasks yes, y/n answers no).
type console interface {
	ReadLine(prompt string, history bool) (string, error)
	// SetCompleter sets what Tab completes (on a terminal; elsewhere it does nothing).
	SetCompleter(func(line string) []string)
	Close()
}

// newConsole picks the line editor when both stdin and stdout are terminals.
func newConsole() console {
	if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		if c, err := newLinerConsole(); err == nil {
			return c
		}
	}
	return &plainConsole{r: bufio.NewReader(os.Stdin), w: os.Stdout}
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// plainConsole prints the prompt and reads a line. The terminal, if any, does the editing.
type plainConsole struct {
	r *bufio.Reader
	w io.Writer
}

func (p *plainConsole) ReadLine(prompt string, _ bool) (string, error) {
	fmt.Fprint(p.w, prompt)
	line, err := p.r.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func (p *plainConsole) SetCompleter(func(string) []string) {}

func (p *plainConsole) Close() {}

// linerConsole edits the line with liner. liner keeps the terminal in its own mode (no echo, no line
// buffering) from NewLiner until Close; that mode is applied only while a prompt is open, so while a
// task runs the terminal behaves normally and Ctrl+C sends SIGINT, which cancels the task.
type linerConsole struct {
	l          *liner.State
	normal     liner.ModeApplier // the terminal as it was before liner
	editorMode liner.ModeApplier // liner's mode, used during prompts
}

func newLinerConsole() (*linerConsole, error) {
	normal, err := liner.TerminalMode()
	if err != nil {
		return nil, err
	}
	l := liner.NewLiner()
	editorMode, err := liner.TerminalMode()
	if err != nil {
		l.Close()
		return nil, err
	}
	l.SetCtrlCAborts(true)
	if err := normal.ApplyMode(); err != nil {
		l.Close()
		return nil, err
	}
	return &linerConsole{l: l, normal: normal, editorMode: editorMode}, nil
}

func (c *linerConsole) ReadLine(prompt string, history bool) (string, error) {
	_ = c.editorMode.ApplyMode()
	defer c.normal.ApplyMode()
	line, err := c.l.Prompt(prompt)
	switch {
	case errors.Is(err, liner.ErrPromptAborted):
		fmt.Println()
		return "", errAborted
	case errors.Is(err, io.EOF):
		fmt.Println()
		return "", io.EOF
	case err != nil:
		return "", err
	}
	line = strings.TrimSpace(line)
	if history && line != "" {
		c.l.AppendHistory(line)
	}
	return line, nil
}

// SetCompleter: bash-style Tab completion (complete the common part, a second Tab lists the candidates).
func (c *linerConsole) SetCompleter(f func(line string) []string) {
	c.l.SetCompleter(f)
	c.l.SetTabCompletionStyle(liner.TabPrints)
}

// Close restores the terminal. It must run on every way out of the program.
func (c *linerConsole) Close() { c.l.Close() }
