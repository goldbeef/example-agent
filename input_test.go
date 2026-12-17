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
		got, err := c.ReadLine("> ")
		if err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	if _, err := c.ReadLine("> "); !errors.Is(err, io.EOF) {
		t.Errorf("end of input: err = %v, want io.EOF", err)
	}
	if out.String() != "> > > > " {
		t.Errorf("prompts printed = %q", out.String())
	}
}

// TestPlainLoop: Loop hands every line to handle, stops when handle says so, and reports the end of
// input; a question asked from inside handle reads the next line.
func TestPlainLoop(t *testing.T) {
	var out strings.Builder
	c := &plainConsole{r: bufio.NewReader(strings.NewReader("task one\ny\n/exit\nnever read\n")), w: &out}
	var got []string
	err := c.Loop("> ", func(line string) bool {
		got = append(got, line)
		if line == "task one" {
			ans, _ := c.ReadLine("Allow? ")
			got = append(got, "answer:"+ans)
		}
		return line == "/exit"
	})
	if err != nil || strings.Join(got, "|") != "task one|answer:y|/exit" || out.String() != "> Allow? > " {
		t.Errorf("err=%v lines=%q prompts=%q", err, got, out.String())
	}

	c = &plainConsole{r: bufio.NewReader(strings.NewReader("a\n")), w: &out}
	if err := c.Loop("> ", func(string) bool { return false }); !errors.Is(err, io.EOF) {
		t.Errorf("end of input: %v", err)
	}
}
