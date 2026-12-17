package main

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
)

// TestPlainConsole: without a terminal, prompts are printed and lines are read as before,
// including the last line without a newline and multi-byte text.
func TestPlainConsole(t *testing.T) {
	var out strings.Builder
	c := &plainConsole{r: bufio.NewReader(strings.NewReader("  你们好 \ny\nlast")), w: &out}

	for _, want := range []string{"你们好", "y", "last"} {
		got, err := c.ReadLine("> ", true)
		if err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	if _, err := c.ReadLine("> ", false); !errors.Is(err, io.EOF) {
		t.Errorf("end of input: err = %v, want io.EOF", err)
	}
	if out.String() != "> > > > " {
		t.Errorf("prompts printed = %q", out.String())
	}
}
