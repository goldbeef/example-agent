package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
)

// SessionStore keeps one JSON file per session in Dir, named by the session's start time.
// Nothing is ever overwritten by starting a new session. See "Several sessions" in docs/implementation.md.
type SessionStore struct {
	Dir  string
	Keep int // how many of the most recently used sessions to keep; 0 means keep all
}

// SessionInfo describes a saved session for listing.
type SessionInfo struct {
	ID       string
	Modified time.Time
	Messages int
	Title    string // the first user message, shortened
}

const idLayout = "2006-01-02_150405"

// Path returns the file of session id.
func (s SessionStore) Path(id string) string { return filepath.Join(s.Dir, id+".json") }

// ArchivePath returns the file holding what compaction removed from session id (see archive.go).
func (s SessionStore) ArchivePath(id string) string {
	return filepath.Join(s.Dir, id+".archive.jsonl")
}

// NewID returns an unused id based on the current time.
func (s SessionStore) NewID() string {
	base := time.Now().Format(idLayout)
	id := base
	for i := 2; ; i++ {
		if _, err := os.Stat(s.Path(id)); errors.Is(err, os.ErrNotExist) {
			return id
		}
		id = fmt.Sprintf("%s-%d", base, i)
	}
}

// List returns the saved sessions, most recently used first.
func (s SessionStore) List() ([]SessionInfo, error) {
	files, err := filepath.Glob(filepath.Join(s.Dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var out []SessionInfo
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		info := SessionInfo{ID: strings.TrimSuffix(filepath.Base(f), ".json"), Modified: st.ModTime()}
		if data, err := os.ReadFile(f); err == nil {
			var msgs []openai.ChatCompletionMessageParamUnion
			if json.Unmarshal(data, &msgs) == nil {
				info.Messages = len(msgs)
				for _, m := range msgs {
					if mi := inspect(m); mi.Role == "user" && !strings.HasPrefix(mi.Text, summaryPrefix) {
						info.Title = truncate(strings.Join(strings.Fields(mi.Text), " "), 60)
						break
					}
				}
			}
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })
	return out, nil
}

// Latest returns the id of the most recently used session, or "" if there is none.
func (s SessionStore) Latest() (string, error) {
	list, err := s.List()
	if err != nil || len(list) == 0 {
		return "", err
	}
	return list[0].ID, nil
}

// Prune deletes all but the Keep most recently used sessions, never touching keepID (the current one).
func (s SessionStore) Prune(keepID string) error {
	if s.Keep <= 0 {
		return nil
	}
	list, err := s.List()
	if err != nil {
		return err
	}
	kept := 1 // the current session always stays and counts toward Keep
	for _, info := range list {
		if info.ID == keepID {
			continue
		}
		if kept < s.Keep {
			kept++
			continue
		}
		for _, p := range []string{s.Path(info.ID), s.ArchivePath(info.ID)} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// MigrateLegacy moves an old single-session file (.agent/session.json) into the store once,
// with an id from its modification time, so -c still finds it. It returns the new id, or "".
func (s SessionStore) MigrateLegacy(oldPath string) (string, error) {
	st, err := os.Stat(oldPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return "", err
	}
	id := st.ModTime().Format(idLayout)
	if _, err := os.Stat(s.Path(id)); err == nil {
		id += "-legacy"
	}
	if err := os.Rename(oldPath, s.Path(id)); err != nil {
		return "", err
	}
	return id, os.Chtimes(s.Path(id), st.ModTime(), st.ModTime())
}
