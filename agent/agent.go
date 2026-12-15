package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/openai/openai-go/v3"
)

// Agent ties the model, the tools and the conversation history together and drives the agent loop.
// It uses the OpenAI Chat Completions format, so any compatible API works: OpenAI, DeepSeek, Qwen, Ollama and others.
type Agent struct {
	client   openai.Client
	model    string
	tools    map[string]Tool
	toolDefs []openai.ChatCompletionToolUnionParam

	// messages is short-term memory: the full history of this session, sent to the model on every turn.
	messages []openai.ChatCompletionMessageParamUnion

	// MaxTurns caps how many times one task may call the model, to prevent endless loops.
	MaxTurns int
	// Confirm asks the user before a write runs; returning false rejects it.
	Confirm func(toolName string, input json.RawMessage) bool
	// OnToolCall is called on every tool call, to show what the agent is doing (observability).
	OnToolCall func(name string, input json.RawMessage)
	// OnText, if set, turns on streaming: it is called with each piece of the model's text as it arrives.
	OnText func(delta string)

	// ContextLimit is the token budget for the history; it is compacted at 75% of it (see context.go). 0 disables.
	ContextLimit int
	// OnCompact is called with a short note whenever the history is compacted.
	OnCompact func(note string)

	// Real prompt size reported by the last API response, and the history length it covered.
	lastPromptTokens int
	lastCount        int
}

// New creates an agent. system is the system prompt (usually SystemPrompt plus long-term memory).
func New(client openai.Client, model, system string, tools []Tool) *Agent {
	a := &Agent{
		client:   client,
		model:    model,
		tools:    map[string]Tool{},
		MaxTurns: 20,
		// The system prompt is the first message in the history, with role system.
		messages: []openai.ChatCompletionMessageParamUnion{openai.SystemMessage(system)},
	}
	for _, t := range tools {
		a.tools[t.Def.Name] = t
		a.toolDefs = append(a.toolDefs, openai.ChatCompletionFunctionTool(t.Def))
	}
	return a
}

// Run handles one user message: it calls the model and tools in a loop until the model gives a final answer.
func (a *Agent) Run(ctx context.Context, userInput string) (string, error) {
	checkpoint := len(a.messages) // roll back on error so the history stays valid
	a.messages = append(a.messages, openai.UserMessage(userInput))

	for turn := 0; turn < a.MaxTurns; turn++ {
		// 0. Keep the history within budget. Compaction removes old messages, so shift the checkpoint too.
		checkpoint -= a.compact(ctx)

		// 1. Call the model with the tool definitions and the full history (streamed if OnText is set).
		resp, err := a.complete(ctx)
		if err != nil {
			if ctx.Err() != nil { // cancelled by the user: keep what was done, see interrupt
				return "", a.interrupt(ctx.Err())
			}
			a.messages = a.messages[:checkpoint]
			return "", err
		}
		if len(resp.Choices) == 0 {
			a.messages = a.messages[:checkpoint]
			return "", errors.New("the model returned no choices")
		}
		a.lastPromptTokens, a.lastCount = int(resp.Usage.PromptTokens), len(a.messages)
		choice := resp.Choices[0]
		msg := choice.Message

		// 2. Append the model's reply (including tool_calls) to the history.
		a.messages = append(a.messages, msg.ToParam())

		// 3. Check for refusal and truncation.
		if msg.Refusal != "" {
			return "[the model refused] " + msg.Refusal, nil
		}
		if choice.FinishReason == "length" {
			return msg.Content + "\n[output hit the length limit and was cut off]", nil
		}

		// 4. No tool calls means the task is done.
		//    (Don't rely on finish_reason == "tool_calls" alone: some compatible APIs return "stop" even with tool calls.)
		if len(msg.ToolCalls) == 0 {
			return msg.Content, nil
		}

		// 5. Run each tool call. Each result is its own role: tool message, matched by tool_call_id.
		for _, tc := range msg.ToolCalls {
			if ctx.Err() != nil {
				return "", a.interrupt(ctx.Err())
			}
			a.messages = append(a.messages, openai.ToolMessage(a.runTool(ctx, tc), tc.ID))
		}
	}
	return "", fmt.Errorf("exceeded the maximum of %d turns; task not finished", a.MaxTurns)
}

// interruptedNote ends the history of a task the user cancelled, so the model knows what happened.
const interruptedNote = "[Interrupted by the user before the task was finished.]"

// interrupt is called when the user cancels a task. Instead of rolling back, it keeps the finished
// part of the task and repairs the history so it stays valid: any tool call without a result gets
// a "cancelled" result (the API rejects a tool call without one), then a closing assistant note.
func (a *Agent) interrupt(err error) error {
	answered := map[string]bool{}
	for i := len(a.messages) - 1; i >= 1; i-- {
		info := inspect(a.messages[i])
		if info.Role == "tool" {
			answered[info.ToolCallID] = true
			continue
		}
		if info.Role == "assistant" {
			for _, id := range info.CallIDs {
				if !answered[id] {
					a.messages = append(a.messages, openai.ToolMessage("cancelled by the user", id))
				}
			}
		}
		break
	}
	a.messages = append(a.messages, openai.AssistantMessage(interruptedNote))
	a.lastPromptTokens = 0
	return err
}

// complete makes one model call. With OnText set it streams and shows text as it arrives;
// either way it returns the complete response, so the loop above does not care which was used.
func (a *Agent) complete(ctx context.Context) (*openai.ChatCompletion, error) {
	// Only basic parameters that every compatible API supports, for portability.
	params := openai.ChatCompletionNewParams{
		Model:    a.model,
		Messages: a.messages,
		Tools:    a.toolDefs,
	}
	if a.OnText == nil {
		return a.client.Chat.Completions.New(ctx, params)
	}

	// Ask for token usage in the final chunk (used by context management). Services that
	// don't support it just leave usage empty, and the agent falls back to its own estimate.
	params.StreamOptions = openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)}
	stream := a.client.Chat.Completions.NewStreaming(ctx, params)
	defer stream.Close()

	// The accumulator stitches the chunks (text pieces, tool-call argument pieces) back into one message.
	var acc openai.ChatCompletionAccumulator
	for stream.Next() {
		chunk := stream.Current()
		if !acc.AddChunk(chunk) {
			return nil, errors.New("received an invalid stream chunk")
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			a.OnText(chunk.Choices[0].Delta.Content)
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	return &acc.ChatCompletion, nil
}

// runTool runs one tool call. On failure the error goes into the result text so the model can adjust.
func (a *Agent) runTool(ctx context.Context, tc openai.ChatCompletionMessageToolCallUnion) string {
	if tc.Type != "function" {
		return fmt.Sprintf("error: unsupported tool type %q", tc.Type)
	}
	name, input := tc.Function.Name, json.RawMessage(tc.Function.Arguments)
	if a.OnToolCall != nil {
		a.OnToolCall(name, input)
	}
	out, err := a.callTool(ctx, name, input)
	if err != nil {
		return "error: " + err.Error()
	}
	return out
}

func (a *Agent) callTool(ctx context.Context, name string, input json.RawMessage) (string, error) {
	tool, ok := a.tools[name]
	if !ok {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	if tool.NeedsConfirm {
		if a.Confirm == nil || !a.Confirm(name, input) {
			return "", fmt.Errorf("the user rejected this %s call", name)
		}
		if ctx.Err() != nil { // Ctrl+C while the confirmation prompt was open: don't write
			return "", errors.New("cancelled by the user")
		}
	}
	return tool.Run(ctx, input)
}
