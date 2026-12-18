package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"example-agent/agent"
)

func TestFakeServer(t *testing.T) {
	f := newFakeServer("db", FakeServer{Tools: []FakeTool{{
		Name: "query",
		Responses: []FakeResponse{
			{Exited: true, Once: true},
			{Match: []string{"SHOW "}, Error: "Parsing failed"},
			{Match: []string{"information_schema", "tables"}, Output: "orders, users"},
		},
	}}})
	call := func(sql string) (string, error) {
		in, _ := json.Marshal(map[string]string{"sql": sql})
		return f.CallTool(context.Background(), "query", in)
	}
	_, err := call("select 1")
	if err == nil || !strings.Contains(err.Error(), "MCP server db exited") || !strings.Contains(err.Error(), "not repeated") {
		t.Fatalf("first call should look like an exited server, got %v", err)
	}
	if _, err := call("show tables"); err == nil || err.Error() != "Parsing failed" {
		t.Errorf("SHOW: got %v", err)
	}
	if out, err := call("SELECT table_name FROM INFORMATION_SCHEMA.TABLES"); err != nil || out != "orders, users" {
		t.Errorf("tables: %q %v", out, err)
	}
	if _, err := call("select 1"); err == nil || err.Error() != "no data for this query" {
		t.Errorf("once-rule must not fire again, got %v", err)
	}
	if _, err := f.CallTool(context.Background(), "nope", nil); err == nil {
		t.Error("unknown tool should fail")
	}
}

func TestFakeMCPTools(t *testing.T) {
	taken := map[string]bool{"read_file": true}
	tools, err := fakeMCPTools(map[string]FakeServer{"db": {
		Tools:       []FakeTool{{Name: "query", Description: "Run SQL", Responses: []FakeResponse{{Output: "42"}}}},
		AutoApprove: []string{"query"},
	}}, taken)
	if err != nil || len(tools) != 1 {
		t.Fatalf("%v %v", tools, err)
	}
	tl := tools[0]
	if tl.Def.Name != "mcp__db__query" || !strings.Contains(tl.Def.Description.Value, "[MCP server db] Run SQL") || tl.NeedsConfirm {
		t.Errorf("unexpected tool: %+v", tl.Def)
	}
	if out, err := tl.Run(context.Background(), json.RawMessage(`{}`)); out != "42" || err != nil {
		t.Errorf("run: %q %v", out, err)
	}
	if _, err := fakeMCPTools(map[string]FakeServer{"db": {Tools: []FakeTool{{Name: "query"}}}}, taken); err == nil {
		t.Error("a name clash should be a setup error")
	}
}

func TestGradeInputs(t *testing.T) {
	q := "mcp__db__query"
	checks := map[string]InputCheck{q: {
		MinCalls:     2,
		AnyContains:  []string{"information_schema"},
		NoneContains: []string{"show "},
		When:         []WhenRule{{If: []string{"from shop.orders"}, Unless: []string{"count("}, Then: []string{"limit"}}},
	}}
	good := []toolCall{
		{q, `{"sql":"SELECT table_name FROM information_schema.tables"}`},
		{q, `{"sql":"SELECT id FROM shop.orders ORDER BY id DESC LIMIT 5"}`},
		{q, `{"sql":"SELECT COUNT(*) FROM shop.orders"}`},
		{"read_file", `{"path":"show me"}`},
	}
	if f := gradeInputs(checks, good); len(f) != 0 {
		t.Errorf("should pass: %v", f)
	}
	bad := []toolCall{{q, `{"sql":"SHOW TABLES"}`}, {q, `{"sql":"select * from shop.orders"}`}}
	got := strings.Join(gradeInputs(checks, bad), "\n")
	for _, want := range []string{`no mcp__db__query call contains "information_schema"`, `contains "show "`, `but not ["limit"]`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if f := gradeInputs(checks, nil); !strings.Contains(strings.Join(f, ""), "called 0 times, want at least 2") {
		t.Errorf("min_calls: %v", f)
	}
}

func TestExpandSlash(t *testing.T) {
	skills := []agent.Skill{{Name: "changelog"}}
	for in, want := range map[string]string{
		"/changelog fixed it":  agent.SkillTaskPrompt("changelog", "fixed it"),
		"/changelog":           "/changelog",
		"/help":                "/help",
		"/etc/hosts says what": "/etc/hosts says what",
		"plain task":           "plain task",
	} {
		if got := expandSlash(in, skills); got != want {
			t.Errorf("expandSlash(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFakeResources(t *testing.T) {
	tools, err := fakeMCPTools(map[string]FakeServer{"docs": {
		Resources: []FakeResource{{URI: "docs://a.md", Name: "a", Text: "alpha"}},
	}}, map[string]bool{})
	if err != nil || len(tools) != 2 || tools[0].Def.Name != "mcp_list_resources" {
		t.Fatalf("%v %v", tools, err)
	}
	if out, err := tools[1].Run(context.Background(), json.RawMessage(`{"server":"docs","uri":"docs://a.md"}`)); out != "alpha" || err != nil {
		t.Errorf("read: %q %v", out, err)
	}
	if _, err := tools[1].Run(context.Background(), json.RawMessage(`{"server":"docs","uri":"docs://b.md"}`)); err == nil {
		t.Error("unknown resource")
	}
}
