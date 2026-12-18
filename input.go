package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	prompt "github.com/elk-language/go-prompt"
	pstrings "github.com/elk-language/go-prompt/strings"
	"golang.org/x/term"
)

// Reading what the user types. On a terminal, elk-language/go-prompt edits the line by character
// (so Backspace removes a whole Chinese character), keeps a history and shows a menu of slash
// commands while typing. Otherwise (pipes, scripts) lines are read plainly.
// See "Line editing" and "Command menu while typing" in docs/implementation.md.

// errAborted is returned when the user presses Ctrl+C at a prompt.
var errAborted = errors.New("aborted at the prompt")

// suggestion is one entry of the command menu.
type suggestion struct{ Text, Description string }

type console interface {
	// Loop shows prompt and calls handle for each line until handle returns true (Loop returns nil),
	// the user presses Ctrl+C (errAborted), or Ctrl+D / the input ends (io.EOF).
	Loop(prompt string, handle func(line string) (quit bool)) error
	// ReadLine asks one question, e.g. "Allow? [y/N] ": no menu, no history.
	// It returns errAborted for Ctrl+C and io.EOF for Ctrl+D or the end of input.
	ReadLine(prompt string) (string, error)
	// SetCompleter sets the menu shown while typing at the Loop prompt (on a terminal only).
	// It returns the entries and where (in runes) the text they replace starts.
	SetCompleter(func(line string) (items []suggestion, start int))
	// Close restores the terminal. It must run on every way out of the program.
	Close()
}

// newConsole picks the line editor when both stdin and stdout are terminals.
func newConsole() console {
	if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		if state, err := term.GetState(int(os.Stdin.Fd())); err == nil {
			return &promptConsole{saved: state}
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

func (p *plainConsole) ReadLine(prompt string) (string, error) {
	fmt.Fprint(p.w, prompt)
	line, err := p.r.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func (p *plainConsole) Loop(prompt string, handle func(string) bool) error {
	for {
		line, err := p.ReadLine(prompt)
		if err != nil {
			return err
		}
		if handle(line) {
			return nil
		}
	}
}

func (p *plainConsole) SetCompleter(func(string) ([]suggestion, int)) {}

func (p *plainConsole) Close() {}

// promptConsole uses go-prompt. go-prompt puts the terminal in raw mode only while a prompt is open
// and restores it before the agent runs a line, so during a task Ctrl+C is a normal SIGINT.
type promptConsole struct {
	saved    *term.State // the terminal as it was at start, restored by Close
	complete func(line string) ([]suggestion, int)
}

func (c *promptConsole) SetCompleter(f func(string) ([]suggestion, int)) { c.complete = f }

// Close restores the terminal, in case the program ends while a prompt is open (e.g. kill -INT).
func (c *promptConsole) Close() { _ = term.Restore(int(os.Stdin.Fd()), c.saved) }

// Loop uses go-prompt's Run rather than Input in a loop: Input asks the completer again after ↓ has
// inserted a suggestion, so the menu shrinks to that one entry; Run does not. Run also keeps the
// history (non-empty lines) for as long as the loop runs.
func (c *promptConsole) Loop(prefix string, handle func(string) bool) error {
	var quit bool
	var stop error // errAborted after Ctrl+C
	p := prompt.New(func(line string) { quit = handle(strings.TrimSpace(line)) }, append(c.common(prefix),
		prompt.WithCompleter(c.menu),
		prompt.WithCompletionOnDown(),
		prompt.WithExitChecker(func(string, bool) bool { return quit || stop != nil }),
		prompt.WithKeyBind(prompt.KeyBind{Key: prompt.ControlC, Fn: func(*prompt.Prompt) bool { stop = errAborted; return false }}),
		// kill -INT while the prompt is open: Run would call os.Exit; end the loop instead.
		prompt.WithInterruptCallback(func(*prompt.Prompt, os.Signal) { stop = errAborted }),
	)...)
	p.Run()
	switch {
	case quit:
		return nil
	case stop != nil:
		return stop
	default: // Run ended without Enter: Ctrl+D on an empty line
		return io.EOF
	}
}

func (c *promptConsole) ReadLine(prefix string) (string, error) {
	var aborted, entered bool
	line := prompt.New(func(string) {}, append(c.common(prefix),
		prompt.WithCompleter(func(prompt.Document) ([]prompt.Suggest, pstrings.RuneNumber, pstrings.RuneNumber) {
			return nil, 0, 0
		}),
		// Input returns "" for an empty Enter and for Ctrl+D alike; this tells them apart.
		prompt.WithExecuteOnEnterCallback(func(*prompt.Prompt, int) (int, bool) { entered = true; return 0, true }),
		prompt.WithExitChecker(func(string, bool) bool { return aborted }),
		prompt.WithKeyBind(prompt.KeyBind{Key: prompt.ControlC, Fn: func(*prompt.Prompt) bool { aborted = true; return false }}),
	)...).Input()
	switch {
	case aborted:
		return "", errAborted
	case !entered:
		return "", io.EOF
	}
	return strings.TrimSpace(line), nil
}

// common holds the options both kinds of prompt use.
func (c *promptConsole) common(prefix string) []prompt.Option {
	return []prompt.Option{
		prompt.WithPrefix(prefix),
		prompt.WithWriter(keepTitle{prompt.NewStdoutWriter()}),
	}
}

// menu turns the completer's suggestions into go-prompt's, replacing what was typed so far. Only when
// the cursor is at the end of the line, so a suggestion never lands in the middle of a word.
func (c *promptConsole) menu(d prompt.Document) ([]prompt.Suggest, pstrings.RuneNumber, pstrings.RuneNumber) {
	if c.complete == nil || d.TextAfterCursor() != "" {
		return nil, 0, 0
	}
	text := d.TextBeforeCursor()
	items, start := c.complete(text)
	var out []prompt.Suggest
	for _, s := range items {
		out = append(out, prompt.Suggest{Text: s.Text, Description: s.Description})
	}
	return out, pstrings.RuneNumber(start), pstrings.RuneCountInString(text)
}

// keepTitle stops go-prompt from clearing the terminal window's title after every prompt.
type keepTitle struct{ prompt.Writer }

func (keepTitle) ClearTitle() {}
