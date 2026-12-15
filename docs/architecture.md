# AI Agent Architecture and Core Modules

2026-11-28

## What an AI agent is

AI agent = LLM + tools + a loop: the model decides which tool to call next, looks at the result, decides the next step, and repeats until the task is done. The key point is that **the model controls the flow**, not hard-coded logic.

| Form | Who decides the next step | Typical examples | When to use |
| --- | --- | --- | --- |
| Single LLM call | No next step | Translation, summarization, classification | One question, one answer |
| Workflow | Your code | Extract → validate → store | Fixed steps you can write down in advance |
| Agent | The model | Fixing bugs, research, working with a file system | The number of steps and the path can't be known in advance |

To decide whether you need an agent, ask four questions: Is the task multi-step and hard to spell out in advance? Is the result worth the higher cost and latency? Is the model good at this kind of task? Can mistakes be detected and rolled back? If any answer is "no", fall back to a workflow or a single call.

## Overall architecture

![AI agent architecture](architecture.svg)

The orchestration layer is the code you write: it sends the system prompt, the conversation history and the tool definitions to the model. The model only *decides*; your tool functions are always what actually touch the outside world.

## Core modules

An agent has six modules. The model, the loop and the tools are required; the other three decide how far it can go.

| Module | Responsibility | Implementation notes | Required |
| --- | --- | --- | --- |
| Model (LLM) | Understands the task, reasons, picks tools and produces arguments | e.g. `claude-opus-5-5` or `gpt-5.5`; some APIs let you control reasoning depth | Yes |
| Agent loop | Repeats "call model → run tools → send results back" | Decides from the response whether to continue or stop; cap the number of turns | Yes |
| Tool system | Lets the model read and change the outside world (files, APIs, databases, search) | Each tool = name + description + JSON Schema + function | Yes |
| System prompt | Defines the role, goals, boundaries and way of working | Say what "done" means; keep it stable to benefit from caching | Recommended |
| Context and memory | Short-term: this conversation's history; long-term: knowledge across sessions | Short-term is the messages array, compacted or trimmed of old tool results when too long; long-term lives in files or a database | Depends on the task |
| Planning | Breaks a big task into steps and tracks progress | Modern models reason on their own, so most cases need no separate planner; a todo tool lets the model record its plan | Optional |

Tool design is the biggest lever on quality: descriptions should say when to use a tool and when not to; results should be short and readable; failures should return an understandable error so the model can correct itself.

## How the agent loop runs

At its core an agent is one while loop: as long as the model asks to call tools, run them, append the results to the conversation and call the model again.

The steps and example code below use the Claude Messages API terms and Python. **This project is actually implemented in Go with the OpenAI Chat Completions format**; the table at the end of this section maps one to the other.

1. The user message goes into the `messages` array and is sent to the model together with `system` and the `tools` definitions.
2. The model's `content` may contain `text`, `thinking` and one or more `tool_use` blocks (with `id`, `name`, `input`).
3. Append the **full** `content` the model returned as an assistant message (not just the text).
4. Run every `tool_use` and append all results as `tool_result` blocks (with `tool_use_id`) in **one** user message. On failure set `is_error: true` rather than dropping the result.
5. Go back to step 1, until `stop_reason` is `end_turn` (done), `max_tokens` (cut off) or `refusal` (refused).

```python
messages = [{"role": "user", "content": task}]
for turn in range(MAX_TURNS):
    resp = client.messages.create(
        model="claude-opus-5-5", max_tokens=16000,
        system=SYSTEM_PROMPT, tools=TOOLS, messages=messages,
    )
    messages.append({"role": "assistant", "content": resp.content})
    if resp.stop_reason != "tool_use":
        break  # end_turn / max_tokens / refusal
    results = []
    for block in resp.content:
        if block.type == "tool_use":
            try:
                out = run_tool(block.name, block.input)
                results.append({"type": "tool_result", "tool_use_id": block.id, "content": out})
            except Exception as e:
                results.append({"type": "tool_result", "tool_use_id": block.id,
                                "content": str(e), "is_error": True})
    messages.append({"role": "user", "content": results})
```

| stop_reason | Meaning | What the loop does |
| --- | --- | --- |
| `tool_use` | The model wants to call tools | Run them and keep looping |
| `end_turn` | The model considers the task done | Output the final answer and exit |
| `max_tokens` | The output was cut off | Raise `max_tokens` or ask the model to continue |
| `refusal` | A safety classifier refused | Read `stop_details`, tell the user or use a fallback |
| `pause_turn` | A long server-side tool task paused | Send it back unchanged so it continues |

**Mapping to this project (OpenAI Chat Completions)**

| Concept | Claude Messages API (the example above) | Chat Completions (this project, `agent/agent.go`) |
| --- | --- | --- |
| System prompt | A separate `system` parameter | The first message in `messages`, with `role: system` |
| The model wants a tool | `tool_use` blocks in `content`; `stop_reason == "tool_use"` | `message.tool_calls`; this project only checks whether it is empty, not `finish_reason` |
| Tool arguments | `input` (an already-parsed JSON object) | `function.arguments` (a JSON string you parse yourself) |
| Sending results back | All results as `tool_result` blocks in **one** user message | Each result is its own `role: tool` message, matched by `tool_call_id` |
| Tool errors | `is_error: true` | No dedicated field; this project puts "error: ..." in the result text |
| Normal finish | `stop_reason == "end_turn"` | The reply has no `tool_calls` |
| Output cut off | `stop_reason == "max_tokens"` | `finish_reason == "length"` |
| Refused | `stop_reason == "refusal"` | `message.refusal` is not empty |

## Production modules

A demo only needs the three required modules; production needs these five as well.

| Module | Problem it solves | Common approach |
| --- | --- | --- |
| Error handling | Network blips, rate limits, tool failures | SDK retries (429/5xx); tool exceptions become error results for the model; cap the turns to avoid endless loops |
| Permissions and safety | The model deleting files, running dangerous commands, prompt injection | Tool allowlists; human confirmation before writes; sandboxed execution; treat tool output as data, not instructions |
| Observability | Not knowing what the model did when something goes wrong | Log each turn's request, tool calls, latency and `usage`; OpenTelemetry if needed |
| Cost and caching | The full history is resent every turn, so tokens grow with each turn | Use prompt caching; keep tools and system stable; tune reasoning effort per task |
| Evaluation (evals) | Not knowing whether a prompt change made things better or worse | Keep 20–50 real tasks with grading criteria and run them after every change |

## Ways to build an agent

To learn the principles, start with a hand-written loop; for a product, prefer whatever means writing less code. The difference comes down to two questions: who writes the loop (the harness), and who provides the runtime environment.

| Approach | What you write | Who runs the loop | Runtime environment | Good for |
| --- | --- | --- | --- | --- |
| Hand-written loop (raw API) | A while loop + tool functions | You | Your own machine | Learning, full control |
| SDK Tool Runner | Only the tool functions (`@beta_tool`) | The SDK | Your own machine | Skipping the loop but self-hosting |
| Managed Agents | Agent config + custom tools | Anthropic's servers | A sandbox container hosted by Anthropic | Long tasks that need bash/files, no ops |
| Claude Agent SDK | A prompt + config | The SDK (same as Claude Code) | Your own machine | An out-of-the-box file/code agent |

Tool Runner and the Agent SDK are different packages: the former is a light loop helper in the `anthropic` SDK that runs only the tools you define; the latter comes with built-in tools for files, bash, search and more.

## This project

This repository is a command-line "file assistant" agent built on the architecture above: you ask it in plain language to view, search and edit local files. It is written in **Go** and calls the model in the **OpenAI Chat Completions compatible format** (`openai-go` v3 SDK), so it can switch between OpenAI, DeepSeek, Qwen, Kimi or local Ollama.

```
example-agent/
├── main.go             # CLI entry point: config, multi-turn REPL, write confirmation, session save/resume
├── agent/
│   ├── agent.go        # Agent loop: call the model, check tool_calls, dispatch tools, send results back
│   ├── tools.go        # Tool definitions and execution: list_files / read_file / search / write_file
│   ├── prompt.go       # System prompt
│   ├── memory.go       # Long-term memory: remember / recall tools + loading at startup
│   ├── session.go      # Session persistence: -c / -r resume a saved conversation
│   ├── sessions.go     # One file per session; -l lists them
│   ├── context.go      # Context management: elide old tool outputs, summarize old turns
│   └── *_test.go       # Tests (a fake server stands in for the model)
└── go.mod              # Depends on github.com/openai/openai-go/v3
```

Learning path (✅ = done):

1. ✅ Full loop: the model combines several tools on its own.
2. ✅ Safety: `write_file` asks the user first; only the workspace directory is accessible.
3. ✅ Multi-turn and memory: history is kept; key facts go into `.agent/memory.md`; sessions can be resumed.
4. ✅ Multiple models: `LLM_BASE_URL` switches between cloud models and local Ollama.
5. ✅ Context management: over 75% of the token budget, old tool outputs are elided first, then old turns are summarized.
6. ✅ Evaluation: `go run ./cmd/eval` grades the agent on a fixed set of tasks.

See the [README](../README.md) and the [implementation notes](implementation.md) for how to run it, configuration and implementation details.
