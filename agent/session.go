package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/openai/openai-go/v3"
)

// 会话持久化：把对话历史存成 JSON 文件，下次启动时可以接着聊。
//
// 不保存第一条 system 消息：恢复时总是用当前的系统提示词（含最新的长期记忆），
// 这样改过的提示词和新记住的事实都能生效。

// SaveSession 把除系统提示词外的对话历史写入 path。
// 先写临时文件再改名，程序在写入过程中被中断也不会留下损坏的文件。
func (a *Agent) SaveSession(path string) error {
	data, err := json.MarshalIndent(a.messages[1:], "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadSession 读取 path 中的对话历史，接在系统提示词后面，返回恢复的消息条数。
// 文件不存在时返回 0，相当于新会话。
func (a *Agent) LoadSession(path string) (int, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var history []openai.ChatCompletionMessageParamUnion
	if err := json.Unmarshal(data, &history); err != nil {
		return 0, err
	}
	a.messages = append(a.messages[:1], history...)
	return len(history), nil
}

// Entry 是给人看的一条历史记录（用于恢复会话时回显）。
type Entry struct {
	Role string // user / assistant / tool
	Text string // 消息文本；assistant 调用工具时为 "🔧 工具名 参数"
}

// Transcript 把对话历史（不含系统提示词）转换成便于展示的条目。
func (a *Agent) Transcript() []Entry {
	var out []Entry
	for _, m := range a.messages[1:] {
		// 先序列化成 JSON 再按通用结构读取，避免逐个处理 SDK 的 union 类型。
		raw, err := json.Marshal(m)
		if err != nil {
			continue
		}
		var msg struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			ToolCalls []struct {
				Function struct{ Name, Arguments string } `json:"function"`
			} `json:"tool_calls"`
		}
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if text := contentText(msg.Content); text != "" {
			out = append(out, Entry{msg.Role, text})
		}
		for _, tc := range msg.ToolCalls {
			out = append(out, Entry{msg.Role, "🔧 " + tc.Function.Name + " " + tc.Function.Arguments})
		}
	}
	return out
}

// contentText 取出消息文本：content 可能是字符串，也可能是 [{type:text,text:...}] 数组。
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct{ Text string }
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}
