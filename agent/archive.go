package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/openai/openai-go/v3"
)

// Archive: compaction replaces old messages, and the session file is then overwritten with the
// compacted history. To keep the originals, every compaction step first hands the messages it is
// about to replace to Agent.Archive. main.go appends them to <session>.archive.jsonl.
// See "Archive before compacting" in docs/implementation.md.

// ArchiveEntry is one compaction step: what was removed and, for a summary, what replaced it.
type ArchiveEntry struct {
	Time     time.Time                                `json:"time"`
	Kind     string                                   `json:"kind"`              // "elide" or "summarize"
	Summary  string                                   `json:"summary,omitempty"` // the text that replaced Messages
	Messages []openai.ChatCompletionMessageParamUnion `json:"messages"`          // the originals, in session-file format
}

// archive hands an entry to the Archive callback. A failure is reported but does not stop
// compaction: the context limit is hard, the archive is best effort.
func (a *Agent) archive(e ArchiveEntry) {
	if a.Archive == nil || len(e.Messages) == 0 {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if err := a.Archive(e); err != nil {
		a.logEvent("archive_error", map[string]any{"error": err.Error()})
		if a.OnCompact != nil {
			a.OnCompact(fmt.Sprintf("archiving failed, the removed messages are not kept: %v", err))
		}
	}
}

// AppendArchive appends e as one JSON line to path, creating the file (mode 0600) if needed.
func AppendArchive(path string, e ArchiveEntry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ReadArchive reads every entry of an archive file (used by tests and handy for tools).
func ReadArchive(path string) ([]ArchiveEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []ArchiveEntry
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e ArchiveEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return out, fmt.Errorf("bad archive line: %w", err)
		}
		out = append(out, e)
	}
	return out, nil
}
