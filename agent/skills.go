package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Skills are instructions for specific kinds of tasks, loaded on demand (progressive disclosure):
// only each skill's name and description are in the system prompt; the model calls load_skill to get
// the full SKILL.md when a task matches. See "Skills" in docs/implementation.md.

// SkillsDir is where skills live, relative to the workspace root: one folder per skill, each with a SKILL.md.
const SkillsDir = ".agent/skills"

const (
	maxSkills         = 30    // skills listed in the system prompt
	maxSkillDescChars = 300   // a description longer than this is clipped
	maxSkillBodyChars = 20000 // a SKILL.md body longer than this is clipped
	maxSkillFiles     = 50    // extra files listed by load_skill
)

var skillName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Skill is one skill found in SkillsDir.
type Skill struct {
	Name        string
	Description string
	Dir         string // relative to the workspace root, e.g. .agent/skills/changelog
}

// Skills finds and serves the skills of a workspace.
type Skills struct {
	WS Workspace
}

// Load scans SkillsDir. It returns the valid skills, sorted by name, and a warning for each one it skipped.
func (s Skills) Load() ([]Skill, []string, error) {
	dir, err := s.WS.resolve(SkillsDir)
	if err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var skills []Skill
	var warnings []string
	seen := map[string]string{}
	for _, e := range entries {
		rel := filepath.ToSlash(filepath.Join(SkillsDir, e.Name()))
		path, err := s.WS.resolve(rel + "/SKILL.md")
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		if st, err := os.Stat(filepath.Dir(path)); err != nil || !st.IsDir() {
			continue // a stray file, not a skill folder
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // a folder without SKILL.md is not a skill
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		meta, _ := parseSkill(string(data))
		name := meta["name"]
		if name == "" {
			name = e.Name()
		}
		switch {
		case !skillName.MatchString(name):
			warnings = append(warnings, fmt.Sprintf("%s: skipped, name %q must be lowercase letters, digits and -", rel, name))
		case meta["description"] == "":
			warnings = append(warnings, fmt.Sprintf("%s: skipped, SKILL.md has no description in its front matter", rel))
		case seen[name] != "":
			warnings = append(warnings, fmt.Sprintf("%s: skipped, name %q is already used by %s", rel, name, seen[name]))
		default:
			seen[name] = rel
			skills = append(skills, Skill{Name: name, Description: truncate(meta["description"], maxSkillDescChars), Dir: rel})
		}
	}
	sort.Slice(skills, func(i, j int) bool { return skills[i].Name < skills[j].Name })
	if len(skills) > maxSkills {
		warnings = append(warnings, fmt.Sprintf("%d skills found; only the first %d (by name) are offered", len(skills), maxSkills))
		skills = skills[:maxSkills]
	}
	return skills, warnings, nil
}

// parseSkill splits a SKILL.md into its front matter (only single-line "key: value" pairs) and body.
// A file without front matter is all body.
func parseSkill(text string) (map[string]string, string) {
	meta := map[string]string{}
	text = strings.TrimPrefix(text, "\uFEFF")
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return meta, strings.TrimSpace(text)
	}
	for i := 1; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "---" {
			return meta, strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue // nested or multi-line YAML is not supported
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		meta[strings.TrimSpace(key)] = value
	}
	return map[string]string{}, strings.TrimSpace(text) // no closing ---: not front matter
}

// SkillTaskPrompt is the message sent to the model for "/<skill> <task>" at the prompt (and in evals).
func SkillTaskPrompt(skill, task string) string {
	return fmt.Sprintf("Use the skill %q for this task (call load_skill first): %s", skill, task)
}

// SkillsPromptSection lists the skills for the system prompt; empty if there are none.
func SkillsPromptSection(skills []Skill) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n<skills>\nSkills are instructions for specific kinds of tasks, written for this project. Only their descriptions are listed here.\n" +
		"When a task matches a skill's description, call load_skill with its name before any other tool, then follow its instructions. " +
		"Files a skill mentions are in its folder; read them with read_file.\n")
	for _, sk := range skills {
		fmt.Fprintf(&b, "- %s: %s\n", sk.Name, strings.Join(strings.Fields(sk.Description), " "))
	}
	b.WriteString("</skills>")
	return b.String()
}

// Tool returns load_skill, which serves the skills found by Load.
func (s Skills) Tool(skills []Skill) Tool {
	return Tool{
		Def: tool("load_skill",
			"Load the full instructions of a skill listed in <skills>. Call it when the task matches the skill's description, before doing the task.",
			schema(map[string]any{"name": str("The skill's name, as listed in <skills>")}, "name")),
		Run: func(_ context.Context, raw json.RawMessage) (string, error) {
			in, err := decode[struct{ Name string }](raw)
			if err != nil {
				return "", err
			}
			return s.load(skills, in.Name)
		},
	}
}

// load reads a skill's SKILL.md again (so edits apply at once) and lists the other files in its folder.
func (s Skills) load(skills []Skill, name string) (string, error) {
	var sk *Skill
	var names []string
	for i := range skills {
		names = append(names, skills[i].Name)
		if skills[i].Name == name {
			sk = &skills[i]
		}
	}
	if sk == nil {
		return "", fmt.Errorf("no skill named %q; available: %s", name, strings.Join(names, ", "))
	}
	path, err := s.WS.resolve(sk.Dir + "/SKILL.md")
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	_, body := parseSkill(string(data))
	if r := []rune(body); len(r) > maxSkillBodyChars {
		body = string(r[:maxSkillBodyChars]) + "\n[… SKILL.md clipped]"
	}

	var files []string
	dir, _ := s.WS.resolve(sk.Dir)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real // WalkDir does not descend into a symlinked root
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || len(files) >= maxSkillFiles {
			return nil
		}
		if rel, err := filepath.Rel(dir, p); err == nil && rel != "SKILL.md" {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	var b strings.Builder
	fmt.Fprintf(&b, "Skill %s (folder: %s)\n", sk.Name, sk.Dir)
	if len(files) > 0 {
		fmt.Fprintf(&b, "Other files in the folder: %s\n", strings.Join(files, ", "))
	}
	b.WriteString("\n" + body)
	return b.String(), nil
}
