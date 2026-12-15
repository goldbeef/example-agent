package main

import (
	"testing"

	"example-agent/agent"
)

func TestUsageLine(t *testing.T) {
	task := agent.Usage{Calls: 3, Input: 5210, Cached: 3840, Output: 412}
	session := agent.Usage{Calls: 9, Input: 17000, Output: 1034}

	if got, want := usageLine(task, session, prices{}), "  📊 3 model calls · 5,210 in (3,840 cached) · 412 out · session: 18,034 tokens"; got != want {
		t.Errorf("no prices:\n got %q\nwant %q", got, want)
	}
	// (1370*1.25 + 3840*0.125 + 412*10) / 1e6 = 0.0063125
	p := prices{input: 1.25, cached: 0.125, output: 10}
	if got, want := usageLine(task, session, p), "  📊 3 model calls · 5,210 in (3,840 cached) · 412 out · ~$0.0063 · session: 18,034 tokens"; got != want {
		t.Errorf("with prices:\n got %q\nwant %q", got, want)
	}
	if got := usageLine(agent.Usage{Calls: 1, Input: 7, Output: 2}, session, prices{}); got != "  📊 1 model call · 7 in · 2 out · session: 18,034 tokens" {
		t.Errorf("single call: %q", got)
	}
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567"} {
		if got := commas(n); got != want {
			t.Errorf("commas(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestLoadPrices(t *testing.T) {
	t.Setenv("LLM_PRICE_INPUT", "2")
	t.Setenv("LLM_PRICE_OUTPUT", "8")
	p, err := loadPrices()
	if err != nil || p != (prices{input: 2, cached: 2, output: 8}) {
		t.Errorf("p=%+v err=%v (cached should default to the input price)", p, err)
	}
	t.Setenv("LLM_PRICE_OUTPUT", "cheap")
	if _, err := loadPrices(); err == nil {
		t.Error("a non-number price should fail")
	}
}
