package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/openai/openai-go/v3"
)

// Observability: the agent counts token usage and emits events through Agent.Log.
// The CLI turns events into a JSON Lines file (see JSONLLogger). See docs/implementation.md.

// Usage adds up token usage over model calls.
type Usage struct {
	Calls  int // model calls
	Input  int // prompt tokens, including cached ones
	Cached int // prompt tokens served from the prompt cache
	Output int // completion tokens
}

func (u *Usage) add(cu openai.CompletionUsage) {
	u.Calls++
	u.Input += int(cu.PromptTokens)
	u.Cached += int(cu.PromptTokensDetails.CachedTokens)
	u.Output += int(cu.CompletionTokens)
}

// Total is all tokens, input plus output.
func (u Usage) Total() int { return u.Input + u.Output }

// count records one call's usage in the task and session totals.
func (a *Agent) count(cu openai.CompletionUsage) {
	a.TaskUsage.add(cu)
	a.SessionUsage.add(cu)
}

// logEvent sends an event to Agent.Log, if set.
func (a *Agent) logEvent(event string, fields map[string]any) {
	if a.Log != nil {
		a.Log(event, fields)
	}
}

// maxLogText caps long values (file contents, user input) in log events.
const maxLogText = 500

// JSONLLogger returns an Agent.Log function that appends one JSON object per event to path.
func JSONLLogger(path string) (log func(event string, fields map[string]any), closeFn func() error, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, err
	}
	var mu sync.Mutex
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	log = func(event string, fields map[string]any) {
		rec := map[string]any{"time": time.Now().Format(time.RFC3339Nano), "event": event}
		for k, v := range fields {
			rec[k] = v
		}
		mu.Lock()
		defer mu.Unlock()
		_ = enc.Encode(rec) // logging must never break the agent
	}
	return log, f.Close, nil
}
