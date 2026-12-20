package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openai/openai-go/v3"
)

// Context management: the history is sent to the model on every turn, so it keeps growing until it
// no longer fits in the model's context window (and every turn costs more). Before each model call,
// if the history is estimated to be over 75% of ContextLimit, it is compacted in two steps:
//
//  1. Cheap: old tool outputs the model has already acted on are replaced by a short placeholder
//     (the 3 most recent ones are kept). No model call needed.
//  2. If that is not enough: everything before the last 2 user turns is summarized by the model into
//     a single summary message.
//
// The system prompt and the most recent turns are never touched.

const (
	keepTurns       = 2   // user turns kept verbatim when summarizing
	keepToolResults = 3   // recent tool outputs kept verbatim when eliding
	elideMinChars   = 500 // tool outputs shorter than this are not worth eliding
	elidedText      = "[old tool output removed to save context; call the tool again if you need it]"
	summaryPrefix   = "[Summary of the earlier conversation, written automatically to save context]\n"
)

const summarizePrompt = `You compress the history of a conversation between a user and a file assistant agent.
Write a concise summary that lets the agent continue the work without the original messages. Keep:
- what the user asked for, their preferences and decisions
- files that were read, created or changed, and the important facts found in them
- what is done and what is still open
Leave out greetings and anything not needed to continue. Write the summary in the same language as the transcript.`

// The last sentence was measured (see "Summary language" in docs/implementation.md): "the language of
// the conversation" gave German for a short English history in up to 6 of 16 runs, and "the language
// the user writes in" was worse (Spanish); "the same language as the transcript" got 64 of 64 right.

// estimateTokens guesses the token count of the history.
// If the last API response reported real usage, it starts from that and only estimates messages added since.
func (a *Agent) estimateTokens() int {
	if a.lastPromptTokens > 0 && a.lastCount <= len(a.messages) {
		return a.lastPromptTokens + roughTokens(a.messages[a.lastCount:])
	}
	return roughTokens(a.messages)
}

// roughTokens is a deliberately simple estimate: about 3 bytes of JSON per token.
// (English is ~4 bytes per token, Chinese ~3 bytes per character, so this errs on the high side.)
func roughTokens(msgs []openai.ChatCompletionMessageParamUnion) int {
	n := 0
	for _, m := range msgs {
		raw, _ := json.Marshal(m)
		n += len(raw)/bytesPerToken + 4
	}
	return n
}

// bytesPerToken is the rough estimate used everywhere: about 3 bytes per token.
const bytesPerToken = 3

// EstimateTokens guesses the token count of plain text with the same rough rule.
func EstimateTokens(s string) int { return len(s) / bytesPerToken }

// compact shrinks the history if it is over budget. It returns how many messages were removed,
// so Run can shift its rollback checkpoint.
func (a *Agent) compact(ctx context.Context) int {
	threshold := a.ContextLimit * 3 / 4
	if a.ContextLimit <= 0 || a.estimateTokens() <= threshold {
		return 0
	}
	removed, _, _ := a.compactSteps(ctx, func() bool { return roughTokens(a.messages) > threshold }, "")
	return removed
}

// CompactResult says what Compact did. Before and After are estimated tokens.
type CompactResult struct {
	Before, After int
	Elided        bool // old tool outputs were replaced
	Summarized    int  // messages removed by summarizing (net: the summary replaces them); 0 when there were too few turns
}

// Compact compacts the history now, whatever its size (the /compact command): old tool outputs are
// elided and everything before the last 2 user turns is summarized. focus, if set, tells the
// summarizer what else to keep. Nothing to do means no model call.
func (a *Agent) Compact(ctx context.Context, focus string) (CompactResult, error) {
	r := CompactResult{Before: a.estimateTokens()}
	var err error
	r.Summarized, r.Elided, err = a.compactSteps(ctx, func() bool { return true }, focus)
	r.After = a.estimateTokens()
	return r, err
}

// compactSteps runs the two steps: eliding, then summarizing when needed() says the history is
// still too big. It reports and logs the result.
func (a *Agent) compactSteps(ctx context.Context, needed func() bool, focus string) (removed int, elided bool, err error) {
	before := a.estimateTokens()

	// Step 1: elide old tool outputs.
	originals := a.elideToolResults()
	elided = len(originals) > 0
	if elided {
		a.lastPromptTokens = 0 // the real usage no longer matches the history
		a.archive(ArchiveEntry{Kind: "elide", Messages: originals})
	}
	if needed() {
		// Step 2: summarize old turns.
		removed, err = a.summarize(ctx, focus)
		if err != nil && ctx.Err() == nil && a.OnCompact != nil {
			a.OnCompact(fmt.Sprintf("summarizing failed, continuing without it: %v", err))
		}
	}
	if elided || removed > 0 {
		note := fmt.Sprintf("context compacted: ~%d → ~%d tokens", before, roughTokens(a.messages))
		a.logEvent("compact", map[string]any{"note": note, "tools_elided": len(originals), "messages_summarized": removed})
		if a.OnCompact != nil {
			a.OnCompact(note)
		}
	}
	return removed, elided, err
}

// ContextTokens estimates how many tokens the history (with the system prompt) takes now.
func (a *Agent) ContextTokens() int { return a.estimateTokens() }

// SystemTokens estimates the system prompt's share of ContextTokens (instructions, skills, memory).
func (a *Agent) SystemTokens() int { return roughTokens(a.messages[:1]) }

// Messages is the number of messages in the history, without the system prompt.
func (a *Agent) Messages() int { return len(a.messages) - 1 }

// Reset starts an empty history (the /clear command): the system prompt stays, and the usage
// counters start over.
func (a *Agent) Reset() {
	a.messages = a.messages[:1]
	a.lastPromptTokens, a.lastCount = 0, 0
	a.TaskUsage, a.SessionUsage = Usage{}, Usage{}
}

// elideToolResults replaces long tool outputs that the model has already responded to,
// except the most recent keepToolResults of them. It returns the original messages it replaced.
func (a *Agent) elideToolResults() []openai.ChatCompletionMessageParamUnion {
	lastAssistant := -1
	for i, m := range a.messages {
		if inspect(m).Role == "assistant" {
			lastAssistant = i
		}
	}
	var seen []int // tool messages before the last assistant message: already acted on
	for i := 1; i < lastAssistant; i++ {
		if inspect(a.messages[i]).Role == "tool" {
			seen = append(seen, i)
		}
	}
	if len(seen) <= keepToolResults {
		return nil
	}
	var originals []openai.ChatCompletionMessageParamUnion
	for _, i := range seen[:len(seen)-keepToolResults] {
		info := inspect(a.messages[i])
		if len([]rune(info.Text)) < elideMinChars {
			continue
		}
		originals = append(originals, a.messages[i])
		// The tool_call_id must stay: every tool call needs a matching tool message.
		a.messages[i] = openai.ToolMessage(elidedText, info.ToolCallID)
	}
	return originals
}

// summarize replaces everything between the system prompt and the last keepTurns user turns
// with one summary message. It returns the number of messages removed.
func (a *Agent) summarize(ctx context.Context, focus string) (int, error) {
	// Cut only at a user message, so an assistant tool call is never separated from its tool results.
	// An earlier summary is not a turn: counting it would re-summarize a lone summary for nothing.
	var userIdx []int
	for i, m := range a.messages {
		if info := inspect(m); info.Role == "user" && !isSummary(info.Text) {
			userIdx = append(userIdx, i)
		}
	}
	if len(userIdx) <= keepTurns {
		return 0, nil // nothing old enough to summarize
	}
	cut := userIdx[len(userIdx)-keepTurns]
	if cut <= 1 {
		return 0, nil
	}

	resp, err := a.client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
		Model: a.model,
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(summarizerPrompt(focus)),
			openai.UserMessage(render(a.messages[1:cut])),
		},
	})
	if err != nil {
		return 0, err
	}
	a.count(resp.Usage)
	if len(resp.Choices) == 0 || strings.TrimSpace(resp.Choices[0].Message.Content) == "" {
		return 0, errors.New("the model returned an empty summary")
	}

	// A user message, so it is saved with the session (the system prompt is not).
	text := resp.Choices[0].Message.Content
	a.archive(ArchiveEntry{Kind: "summarize", Summary: text, Messages: a.messages[1:cut]})
	summary := openai.UserMessage(summaryPrefix + text)
	kept := append([]openai.ChatCompletionMessageParamUnion{a.messages[0], summary}, a.messages[cut:]...)
	removed := len(a.messages) - len(kept)
	a.messages = kept
	a.lastPromptTokens = 0
	return removed, nil
}

// summarizerPrompt adds the user's /compact instructions after the fixed rules.
func summarizerPrompt(focus string) string {
	if focus = strings.TrimSpace(focus); focus == "" {
		return summarizePrompt
	}
	return summarizePrompt + "\nThe user also asked to keep the following, wherever these messages mention it: " + focus +
		"\nIf these messages do not mention it, leave it out without comment (the latest turns are kept separately)."
}

// isSummary reports whether a user message is a summary written by compaction.
func isSummary(text string) bool { return strings.HasPrefix(text, summaryPrefix) }

// render turns messages into plain text for the summarizer.
// Plain text avoids sending tool messages without their tool definitions.
func render(msgs []openai.ChatCompletionMessageParamUnion) string {
	var b strings.Builder
	for _, m := range msgs {
		info := inspect(m)
		if info.Text != "" {
			text := info.Text
			if info.Role == "tool" {
				text = truncate(text, 2000)
			}
			fmt.Fprintf(&b, "[%s] %s\n\n", info.Role, text)
		}
		for _, call := range info.Calls {
			fmt.Fprintf(&b, "[%s calls tool] %s\n\n", info.Role, call)
		}
	}
	return b.String()
}

// msgInfo is the generic view of one message.
type msgInfo struct {
	Role       string
	Text       string
	ToolCallID string
	Calls      []string // "name arguments" for each tool call of an assistant message
	CallIDs    []string // the id of each tool call
}

// inspect reads a message through JSON, which works for every SDK union variant
// (including messages restored from session.json).
func inspect(m openai.ChatCompletionMessageParamUnion) msgInfo {
	raw, err := json.Marshal(m)
	if err != nil {
		return msgInfo{}
	}
	var msg struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"tool_call_id"`
		ToolCalls  []struct {
			ID       string                           `json:"id"`
			Function struct{ Name, Arguments string } `json:"function"`
		} `json:"tool_calls"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return msgInfo{}
	}
	info := msgInfo{Role: msg.Role, Text: contentText(msg.Content), ToolCallID: msg.ToolCallID}
	for _, tc := range msg.ToolCalls {
		info.Calls = append(info.Calls, tc.Function.Name+" "+tc.Function.Arguments)
		info.CallIDs = append(info.CallIDs, tc.ID)
	}
	return info
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
