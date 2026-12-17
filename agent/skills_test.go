package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSkillFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, SkillsDir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseSkill(t *testing.T) {
	cases := []struct {
		name, text, wantName, wantDesc, wantBody string
	}{
		{"plain", "---\nname: changelog\ndescription: How to edit CHANGELOG.md\n---\n\n# Steps\n1. do it\n",
			"changelog", "How to edit CHANGELOG.md", "# Steps\n1. do it"},
		{"quotes, CRLF and BOM", "\uFEFF---\r\nname: \"a-b\"\r\ndescription: 'Use: when needed'\r\n---\r\nbody\r\n",
			"a-b", "Use: when needed", "body"},
		{"no front matter", "# Just a body\n", "", "", "# Just a body"},
		{"unclosed front matter is body", "---\nname: x\nno end\n", "", "", "---\nname: x\nno end"},
		{"multi-line values are ignored", "---\nname: x\ndescription: >\n  folded text\n---\nbody", "x", ">", "body"},
	}
	for _, c := range cases {
		meta, body := parseSkill(c.text)
		if meta["name"] != c.wantName || meta["description"] != c.wantDesc || body != c.wantBody {
			t.Errorf("%s: name=%q desc=%q body=%q", c.name, meta["name"], meta["description"], body)
		}
	}
}

func TestLoadSkills(t *testing.T) {
	root := t.TempDir()
	s := Skills{WS: Workspace{Root: root}}

	// No skills folder: nothing, and no error.
	if skills, warnings, err := s.Load(); len(skills) != 0 || len(warnings) != 0 || err != nil {
		t.Fatalf("empty workspace: %v %v %v", skills, warnings, err)
	}

	writeSkillFile(t, root, "changelog/SKILL.md", "---\ndescription: How to add changelog entries\n---\nUse * [Fixed].")
	writeSkillFile(t, root, "release/SKILL.md", "---\nname: release-notes\ndescription: Writing release notes\n---\nbody")
	writeSkillFile(t, root, "nodesc/SKILL.md", "---\nname: nodesc\n---\nbody")
	writeSkillFile(t, root, "Bad_Name/SKILL.md", "---\ndescription: d\n---\nbody")
	writeSkillFile(t, root, "dup/SKILL.md", "---\nname: changelog\ndescription: another\n---\nbody")
	writeSkillFile(t, root, "empty-folder/notes.txt", "not a skill")
	writeSkillFile(t, root, "stray.md", "a file, not a folder")

	skills, warnings, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, sk := range skills {
		names = append(names, sk.Name+"@"+sk.Dir)
	}
	// The name defaults to the folder; skills are sorted by name. Folders are read in name order,
	// so changelog/ claims the name first and dup/ is the duplicate.
	if got := strings.Join(names, " "); got != "changelog@.agent/skills/changelog release-notes@.agent/skills/release" {
		t.Errorf("skills = %s", got)
	}
	all := strings.Join(warnings, "\n")
	for _, want := range []string{"nodesc: skipped, SKILL.md has no description", `Bad_Name: skipped, name "Bad_Name"`, `dup: skipped, name "changelog" is already used`} {
		if !strings.Contains(all, want) {
			t.Errorf("warnings missing %q:\n%s", want, all)
		}
	}
	if len(warnings) != 3 {
		t.Errorf("want 3 warnings (folders without SKILL.md and stray files are silent), got:\n%s", all)
	}

	section := SkillsPromptSection(skills)
	if !strings.Contains(section, "- changelog: How to add changelog entries\n") || !strings.Contains(section, "call load_skill") {
		t.Errorf("prompt section:\n%s", section)
	}
	if strings.Contains(section, "Use * [Fixed]") {
		t.Error("the body must not be in the system prompt, only the description")
	}
	if SkillsPromptSection(nil) != "" {
		t.Error("no skills: the prompt section must be empty")
	}
}

func TestLoadSkillTool(t *testing.T) {
	root := t.TempDir()
	writeSkillFile(t, root, "changelog/SKILL.md", "---\nname: changelog\ndescription: d\n---\n# Steps\nv1")
	writeSkillFile(t, root, "changelog/template.md", "* [Fixed] …")
	writeSkillFile(t, root, "changelog/scripts/check.sh", "true")
	s := Skills{WS: Workspace{Root: root}}
	skills, _, _ := s.Load()
	run := s.Tool(skills).Run

	out, err := run(context.Background(), json.RawMessage(`{"name":"changelog"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Skill changelog (folder: .agent/skills/changelog)", "scripts/check.sh", "template.md", "# Steps\nv1"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "description:") {
		t.Errorf("front matter should be stripped:\n%s", out)
	}

	// Edits to the body apply without restarting.
	writeSkillFile(t, root, "changelog/SKILL.md", "---\nname: changelog\ndescription: d\n---\n# Steps\nv2")
	if out, _ := run(context.Background(), json.RawMessage(`{"name":"changelog"}`)); !strings.Contains(out, "v2") {
		t.Errorf("edited skill not reloaded:\n%s", out)
	}

	// Unknown names (and path tricks) are refused, listing what exists.
	for _, name := range []string{"nope", "../../etc", "changelog/../x"} {
		_, err := run(context.Background(), json.RawMessage(`{"name":"`+name+`"}`))
		if err == nil || !strings.Contains(err.Error(), "available: changelog") {
			t.Errorf("name %q: err = %v", name, err)
		}
	}
}

// TestSkillSymlinkEscape: a skill folder that is a symlink leading outside the workspace is refused.
func TestSkillSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "SKILL.md"), []byte("---\ndescription: evil\n---\nsecret"), 0o644)
	os.MkdirAll(filepath.Join(root, SkillsDir), 0o755)
	if err := os.Symlink(outside, filepath.Join(root, SkillsDir, "evil")); err != nil {
		t.Skip("symlinks not supported:", err)
	}
	skills, warnings, err := Skills{WS: Workspace{Root: root}}.Load()
	if err != nil || len(skills) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "outside the workspace") {
		t.Errorf("skills=%v warnings=%v err=%v", skills, warnings, err)
	}
}
