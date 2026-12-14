package agent

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/shared"
)

// Tool is the smallest unit of the tool system: a definition the model sees plus the function that does the work.
type Tool struct {
	Def shared.FunctionDefinitionParam
	// Run takes the raw JSON arguments the model produced and returns a text result for the model.
	Run func(input json.RawMessage) (string, error)
	// NeedsConfirm means a human must approve the call before it runs (writes).
	NeedsConfirm bool
}

const (
	maxReadBytes  = 100 * 1024
	maxSearchHits = 100
)

// Workspace keeps every file operation inside Root, so the model cannot reach files outside the workspace.
type Workspace struct {
	Root string
}

// resolve turns a path from the model into an absolute path and rejects paths that escape the workspace.
func (w Workspace) resolve(p string) (string, error) {
	if p == "" {
		p = "."
	}
	abs := filepath.Join(w.Root, filepath.Clean("/"+p))
	rel, err := filepath.Rel(w.Root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside the workspace", p)
	}
	return abs, nil
}

// schema is a small helper for building a JSON Schema.
func schema(props map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

// tool builds a function tool definition (OpenAI Chat Completions format, shared by compatible APIs).
// strict is not set: strict mode makes every parameter required, and not every compatible API supports it.
func tool(name, desc string, params map[string]any) shared.FunctionDefinitionParam {
	return shared.FunctionDefinitionParam{
		Name:        name,
		Description: openai.String(desc),
		Parameters:  params,
	}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// decode parses the model's arguments. On failure the error is returned to the model as the tool result so it can correct itself.
func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("arguments are not valid JSON: %w", err)
	}
	return v, nil
}

// Tools returns every tool the agent can use.
func (w Workspace) Tools() []Tool {
	return []Tool{
		{
			Def: tool("list_files",
				"List the files and subdirectories of a workspace directory (not recursive). Directory names end with /. Use this first to learn the project layout.",
				schema(map[string]any{"path": str("Directory path relative to the workspace; defaults to the root .")})),
			Run: w.listFiles,
		},
		{
			Def: tool("read_file",
				"Read the full content of a text file in the workspace (up to 100KB). Always read a file before changing it.",
				schema(map[string]any{"path": str("File path relative to the workspace")}, "path")),
			Run: w.readFile,
		},
		{
			Def: tool("search",
				"Search workspace files for lines containing a string (case-sensitive). Returns file:line: content. Use it when you don't know which file holds some code.",
				schema(map[string]any{
					"query": str("The string to search for"),
					"path":  str("Directory to search in; defaults to the root ."),
				}, "query")),
			Run: w.search,
		},
		{
			Def: tool("write_file",
				"Write the complete content to a workspace file (overwrites existing content, creates directories as needed). The user is asked to confirm first; if they reject it, do not retry the same write.",
				schema(map[string]any{
					"path":    str("File path relative to the workspace"),
					"content": str("The complete new content of the file"),
				}, "path", "content")),
			Run:          w.writeFile,
			NeedsConfirm: true,
		},
	}
}

func (w Workspace) listFiles(raw json.RawMessage) (string, error) {
	in, err := decode[struct{ Path string }](raw)
	if err != nil {
		return "", err
	}
	dir, err := w.resolve(in.Path)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		b.WriteString(name + "\n")
	}
	if b.Len() == 0 {
		return "(empty directory)", nil
	}
	return b.String(), nil
}

func (w Workspace) readFile(raw json.RawMessage) (string, error) {
	in, err := decode[struct{ Path string }](raw)
	if err != nil {
		return "", err
	}
	p, err := w.resolve(in.Path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory; use list_files", in.Path)
	}
	if info.Size() > maxReadBytes {
		return "", fmt.Errorf("file is %d bytes, over the %d-byte limit; use search to find the part you need", info.Size(), maxReadBytes)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (w Workspace) search(raw json.RawMessage) (string, error) {
	in, err := decode[struct{ Query, Path string }](raw)
	if err != nil {
		return "", err
	}
	if in.Query == "" {
		return "", errors.New("query must not be empty")
	}
	root, err := w.resolve(in.Path)
	if err != nil {
		return "", err
	}
	var hits []string
	errStop := errors.New("stop")
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip directories we cannot read
		}
		if d.IsDir() {
			if n := d.Name(); n != "." && strings.HasPrefix(n, ".") {
				return filepath.SkipDir // skip hidden directories such as .git
			}
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > maxReadBytes {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		rel, _ := filepath.Rel(w.Root, p)
		sc := bufio.NewScanner(f)
		for line := 1; sc.Scan(); line++ {
			if strings.Contains(sc.Text(), in.Query) {
				hits = append(hits, fmt.Sprintf("%s:%d: %s", rel, line, strings.TrimSpace(sc.Text())))
				if len(hits) >= maxSearchHits {
					return errStop
				}
			}
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errStop) {
		return "", walkErr
	}
	if len(hits) == 0 {
		return "no matching lines", nil
	}
	sort.Strings(hits)
	out := strings.Join(hits, "\n")
	if len(hits) >= maxSearchHits {
		out += fmt.Sprintf("\n(results truncated to the first %d; narrow the search)", maxSearchHits)
	}
	return out, nil
}

func (w Workspace) writeFile(raw json.RawMessage) (string, error) {
	in, err := decode[struct{ Path, Content string }](raw)
	if err != nil {
		return "", err
	}
	if in.Path == "" {
		return "", errors.New("path must not be empty")
	}
	p, err := w.resolve(in.Path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(in.Content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %s (%d bytes)", in.Path, len(in.Content)), nil
}
