package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/openai/openai-go/v3"
)

// Session persistence: the conversation history is saved as a JSON file so the next run can pick up where it left off.
//
// The first (system) message is not saved: a resumed session always uses the current system prompt
// (with the latest long-term memory), so prompt changes and newly saved facts take effect.

// SaveSession writes the conversation history, minus the system prompt, to path.
// It writes a temporary file and renames it, so an interrupted write never leaves a corrupt file.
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

// LoadSession reads the history from path, appends it after the system prompt and returns the number of messages restored.
// If the file does not exist it returns 0, which means a new session.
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

// Entry is one human-readable history record (shown when a session is resumed).
type Entry struct {
	Role string // user / assistant / tool
	Text string // message text; for an assistant tool call it is "🔧 tool-name arguments"
}

// Transcript converts the history (without the system prompt) into entries that are easy to display.
func (a *Agent) Transcript() []Entry {
	var out []Entry
	for _, m := range a.messages[1:] {
		// Round-trip through JSON into a generic struct instead of handling each SDK union type.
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

// contentText extracts the message text: content is either a string or a [{type:text,text:...}] array.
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
