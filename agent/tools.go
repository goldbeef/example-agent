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

// Tool 是工具系统的最小单元：给模型看的定义 + 真正干活的函数。
type Tool struct {
	Def shared.FunctionDefinitionParam
	// Run 接收模型生成的原始 JSON 参数，返回给模型看的文本结果。
	Run func(input json.RawMessage) (string, error)
	// NeedsConfirm 为 true 时，执行前要经过人工确认（写操作）。
	NeedsConfirm bool
}

const (
	maxReadBytes  = 100 * 1024
	maxSearchHits = 100
)

// Workspace 把所有文件操作限制在 Root 目录内，防止模型访问工作区外的文件。
type Workspace struct {
	Root string
}

// resolve 把模型给出的相对路径转成绝对路径，并拒绝逃出工作区的路径。
func (w Workspace) resolve(p string) (string, error) {
	if p == "" {
		p = "."
	}
	abs := filepath.Join(w.Root, filepath.Clean("/"+p))
	rel, err := filepath.Rel(w.Root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("路径 %q 不在工作区内", p)
	}
	return abs, nil
}

// schema 是构造 JSON Schema 的小助手。
func schema(props map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

// tool 构造一个 function 工具定义（OpenAI Chat Completions 格式，各家兼容接口通用）。
// 不设置 strict：strict 模式要求所有参数必填，而且不是所有兼容接口都支持。
func tool(name, desc string, params map[string]any) shared.FunctionDefinitionParam {
	return shared.FunctionDefinitionParam{
		Name:        name,
		Description: openai.String(desc),
		Parameters:  params,
	}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// decode 解析模型给的参数；失败时返回的错误会作为 is_error 结果交给模型，让它自己纠正。
func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("参数不是合法 JSON: %w", err)
	}
	return v, nil
}

// Tools 返回 agent 可用的全部工具。
func (w Workspace) Tools() []Tool {
	return []Tool{
		{
			Def: tool("list_files",
				"列出工作区中某个目录下的文件和子目录（不递归）。目录名以 / 结尾。想了解项目结构时先用它。",
				schema(map[string]any{"path": str("相对工作区的目录路径，默认为根目录 .")})),
			Run: w.listFiles,
		},
		{
			Def: tool("read_file",
				"读取工作区中一个文本文件的完整内容（最多 100KB）。修改文件前必须先读。",
				schema(map[string]any{"path": str("相对工作区的文件路径")}, "path")),
			Run: w.readFile,
		},
		{
			Def: tool("search",
				"在工作区文件中搜索包含某个字符串的行（区分大小写），返回 文件:行号: 内容。不知道某段代码在哪个文件时使用。",
				schema(map[string]any{
					"query": str("要搜索的字符串"),
					"path":  str("在哪个目录下搜索，默认为根目录 ."),
				}, "query")),
			Run: w.search,
		},
		{
			Def: tool("write_file",
				"把完整内容写入工作区中的文件（覆盖已有内容，必要时创建目录）。执行前会请求用户确认；用户拒绝时不要重试同样的写入。",
				schema(map[string]any{
					"path":    str("相对工作区的文件路径"),
					"content": str("文件的完整新内容"),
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
		return "（空目录）", nil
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
		return "", fmt.Errorf("%q 是目录，请用 list_files", in.Path)
	}
	if info.Size() > maxReadBytes {
		return "", fmt.Errorf("文件有 %d 字节，超过 %d 字节上限；请用 search 定位需要的部分", info.Size(), maxReadBytes)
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
		return "", errors.New("query 不能为空")
	}
	root, err := w.resolve(in.Path)
	if err != nil {
		return "", err
	}
	var hits []string
	errStop := errors.New("stop")
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 跳过读不了的目录
		}
		if d.IsDir() {
			if n := d.Name(); n != "." && strings.HasPrefix(n, ".") {
				return filepath.SkipDir // 跳过 .git 等隐藏目录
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
		return "没有找到匹配的行", nil
	}
	sort.Strings(hits)
	out := strings.Join(hits, "\n")
	if len(hits) >= maxSearchHits {
		out += fmt.Sprintf("\n（结果已截断为前 %d 条，请缩小搜索范围）", maxSearchHits)
	}
	return out, nil
}

func (w Workspace) writeFile(raw json.RawMessage) (string, error) {
	in, err := decode[struct{ Path, Content string }](raw)
	if err != nil {
		return "", err
	}
	if in.Path == "" {
		return "", errors.New("path 不能为空")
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
	return fmt.Sprintf("已写入 %s（%d 字节）", in.Path, len(in.Content)), nil
}
