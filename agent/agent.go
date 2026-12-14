package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/openai/openai-go/v3"
)

// Agent 把模型、工具和对话历史组合在一起，并驱动 agent 循环。
// 使用 OpenAI Chat Completions 格式：OpenAI、DeepSeek、通义千问、Ollama 等兼容接口都能用。
type Agent struct {
	client   openai.Client
	model    string
	tools    map[string]Tool
	toolDefs []openai.ChatCompletionToolUnionParam

	// messages 是短期记忆：本次会话的完整对话历史，每轮都会发给模型。
	messages []openai.ChatCompletionMessageParamUnion

	// MaxTurns 限制一次任务里最多调用模型的次数，防止死循环。
	MaxTurns int
	// Confirm 在执行写操作前询问用户，返回 false 表示拒绝。
	Confirm func(toolName string, input json.RawMessage) bool
	// OnToolCall 在每次调用工具时回调，用来打印 agent 正在做什么（可观测性）。
	OnToolCall func(name string, input json.RawMessage)
}

// New 创建 agent。system 是系统提示词（通常是 SystemPrompt 加上长期记忆）。
func New(client openai.Client, model, system string, tools []Tool) *Agent {
	a := &Agent{
		client:   client,
		model:    model,
		tools:    map[string]Tool{},
		MaxTurns: 20,
		// 系统提示词是历史里的第一条 system 消息。
		messages: []openai.ChatCompletionMessageParamUnion{openai.SystemMessage(system)},
	}
	for _, t := range tools {
		a.tools[t.Def.Name] = t
		a.toolDefs = append(a.toolDefs, openai.ChatCompletionFunctionTool(t.Def))
	}
	return a
}

// Run 处理一条用户消息：循环调用模型和工具，直到模型给出最终回答。
func (a *Agent) Run(ctx context.Context, userInput string) (string, error) {
	checkpoint := len(a.messages) // 出错时回滚，保持历史合法
	a.messages = append(a.messages, openai.UserMessage(userInput))

	for turn := 0; turn < a.MaxTurns; turn++ {
		// 1. 调用模型：把工具定义和完整历史一起发过去。
		//    只用各家兼容接口都支持的基础参数，保证可移植。
		resp, err := a.client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
			Model:    a.model,
			Messages: a.messages,
			Tools:    a.toolDefs,
		})
		if err != nil {
			a.messages = a.messages[:checkpoint]
			return "", err
		}
		if len(resp.Choices) == 0 {
			a.messages = a.messages[:checkpoint]
			return "", errors.New("模型没有返回任何结果")
		}
		choice := resp.Choices[0]
		msg := choice.Message

		// 2. 把模型的回复（包括 tool_calls）追加到历史。
		a.messages = append(a.messages, msg.ToParam())

		// 3. 检查拒绝和截断。
		if msg.Refusal != "" {
			return "[模型拒绝了请求] " + msg.Refusal, nil
		}
		if choice.FinishReason == "length" {
			return msg.Content + "\n[输出达到长度上限，被截断]", nil
		}

		// 4. 没有工具调用就说明任务完成。
		//    （不只看 finish_reason == "tool_calls"：部分兼容接口带工具调用时也返回 "stop"。）
		if len(msg.ToolCalls) == 0 {
			return msg.Content, nil
		}

		// 5. 执行每个工具调用，每个结果是一条单独的 role: tool 消息，用 tool_call_id 对应。
		for _, tc := range msg.ToolCalls {
			a.messages = append(a.messages, openai.ToolMessage(a.runTool(tc), tc.ID))
		}
	}
	return "", fmt.Errorf("超过最大轮数 %d，任务未完成", a.MaxTurns)
}

// runTool 执行一个工具调用；出错时把错误写进结果文本，让模型自己调整。
func (a *Agent) runTool(tc openai.ChatCompletionMessageToolCallUnion) string {
	if tc.Type != "function" {
		return fmt.Sprintf("错误: 不支持的工具类型 %q", tc.Type)
	}
	name, input := tc.Function.Name, json.RawMessage(tc.Function.Arguments)
	if a.OnToolCall != nil {
		a.OnToolCall(name, input)
	}
	out, err := a.callTool(name, input)
	if err != nil {
		return "错误: " + err.Error()
	}
	return out
}

func (a *Agent) callTool(name string, input json.RawMessage) (string, error) {
	tool, ok := a.tools[name]
	if !ok {
		return "", fmt.Errorf("未知工具 %q", name)
	}
	if tool.NeedsConfirm && (a.Confirm == nil || !a.Confirm(name, input)) {
		return "", fmt.Errorf("用户拒绝了这次 %s 操作", name)
	}
	return tool.Run(input)
}
