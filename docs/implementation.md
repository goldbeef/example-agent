# Go File-Assistant Agent: Implementation Notes

A command-line AI agent written in Go: you ask it in plain language to view, search and edit files in a workspace. It uses a hand-written agent loop, and calls the model in the **OpenAI Chat Completions format** (`openai-go` v3 SDK). That format is the de facto industry standard, so environment variables are enough to switch to OpenAI, DeepSeek, Qwen, Kimi, local Ollama or any other compatible service.

Status: `go build`, `go vet` and `go test ./...` pass. Unit tests cover the tools, long-term memory, session persistence and the full tool-calling loop against a fake server. It has been run end to end with `gpt-5.5` and with local `qwen3:4b` on Ollama.

## Layout

```
example-agent/
├── go.mod
├── main.go             # CLI entry point: config, multi-turn REPL, write confirmation, session save/resume
├── bin/example-agent   # go build output
├── agent/
│   ├── agent.go        # The agent loop (the core)
│   ├── tools.go        # File tools + workspace path restriction
│   ├── memory.go       # Long-term memory: remember / recall tools + loading at startup
│   ├── session.go      # Session persistence: save / restore the history
│   ├── prompt.go       # System prompt
│   ├── tools_test.go   # Tool tests
│   ├── memory_test.go  # Long-term memory tests
│   ├── session_test.go # Session persistence tests
│   └── agent_test.go   # Full loop against a fake Chat Completions server
└── docs/
```

## Configuration: switching model services

| Variable | Purpose | Default |
| --- | --- | --- |
| `LLM_BASE_URL` | Compatible API base URL | `https://api.openai.com/v1` |
| `LLM_API_KEY` | API key | Falls back to `OPENAI_API_KEY` |
| `LLM_MODEL` | Model name | `gpt-5.5` |

Base URLs of common services (names and URLs change; check each provider's docs; the model must support tool calling):

| Service | `LLM_BASE_URL` |
| --- | --- |
| OpenAI | `https://api.openai.com/v1` |
| DeepSeek | `https://api.deepseek.com/v1` |
| Qwen (Alibaba Cloud Model Studio) | `https://dashscope.aliyuncs.com/compatible-mode/v1` |
| Kimi (Moonshot) | `https://api.moonshot.cn/v1` |
| Ollama (local, free) | `http://localhost:11434/v1` |

## Running

```bash
go build -o bin/example-agent .

# OpenAI
LLM_API_KEY=sk-... ./bin/example-agent [workspace dir]

# Local Ollama (install Ollama and pull a model that supports tool calling)
ollama pull qwen3:4b
NO_PROXY=localhost LLM_BASE_URL=http://localhost:11434/v1 LLM_API_KEY=ollama LLM_MODEL=qwen3:4b ./bin/example-agent
```

At startup it prints the model and base URL in use. Try: "What files are in this project?", "Find all TODOs", "Add comments to main.go".

Run the tests (no API key needed): `go test ./...`

## How the modules map to the architecture

| Architecture module | Code | Notes |
| --- | --- | --- |
| Model (LLM) | config in `main.go` | Chosen by `LLM_BASE_URL` + `LLM_MODEL` |
| Agent loop | `Run` in `agent/agent.go` | Call model → check `tool_calls` → run tools → send results back |
| Tool system | `agent/tools.go` | `list_files` / `read_file` / `search` / `write_file` |
| System prompt | `agent/prompt.go` | The first message in the history, with role `system` |
| Context and memory | `Agent.messages` | Short-term memory: the full history, kept locally and sent every turn |
| Session persistence | `agent/session.go` | History saved to `.agent/session.json` after every turn; restored with `-c` |
| Long-term memory | `agent/memory.go` | `.agent/memory.md` in the workspace, appended to the system prompt at startup; the model reads and writes it with `remember` / `recall` |
| Permissions and safety | `Workspace.resolve`, `Tool.NeedsConfirm` | Paths restricted to the workspace; human confirmation before writes |
| Observability | `Agent.OnToolCall` | Prints one 🔧 line per tool call |

## The agent loop (`Run` in `agent/agent.go`)

1. Append the user message to `messages`.
2. Call `client.Chat.Completions.New` with the full history and the tool definitions.
3. Append the model's reply (`msg.ToParam()`, including `tool_calls`) to the history.
4. On a `refusal`, or `finish_reason == "length"`, report it and stop.
5. If the reply has no `tool_calls`, the task is done; return `msg.Content`. It does not rely on `finish_reason == "tool_calls"` alone, because some compatible APIs return `"stop"` even with tool calls.
6. Run each tool call and append its result as its own `role: tool` message (matched by `tool_call_id`), then go back to step 2.

## Trade-offs for portability

- Requests carry only three basic parameters: `model`, `messages`, `tools`. Parameters such as `reasoning_effort` and `max_completion_tokens` are left out, because some compatible APIs reject what they don't recognize.
- Tool definitions don't set `strict`: strict mode makes every parameter required, and not every compatible API supports it.
- A failing tool puts "error: ..." in the result text, because Chat Completions has no `is_error` field.
- History is kept locally, not in server-side storage, so the behavior is the same whichever service you use.

## Tools

| Tool | Parameters | What it does | Needs confirmation |
| --- | --- | --- | --- |
| `list_files` | `path` (optional) | Lists a directory, not recursive; directories end with `/` | No |
| `read_file` | `path` | Reads a text file, up to 100KB | No |
| `search` | `query`, `path` (optional) | Finds lines containing a string, at most 100, skipping hidden directories | No |
| `write_file` | `path`, `content` | Writes the full content, creating directories as needed | Yes |
| `remember` | `fact` | Appends a fact to long-term memory (one line, at most 300 characters, de-duplicated) | No |
| `recall` | `query` (optional) | Looks up long-term memory by keyword; with no keyword, returns everything | No |

## How long-term memory works

```
startup     ──read .agent/memory.md──▶ append to the <memory> part of the system prompt ──▶ the model "remembers" from the start
mid-chat    ──user: "remember I like English comments"──▶ model calls remember ──▶ one line appended to memory.md
next start  ──same file loaded again──▶ it applies in the new session too
```

The model decides what to save and when, following the rules in the system prompt: things the user explicitly asks for, lasting preferences, project conventions; never temporary details or secrets. The file has one entry per line:

```
- [2026-12-04] The user wants code comments in English
```

Try it: say "Remember: always write code comments in English", `exit`, start again, and ask "What preferences do you remember?".

## Session persistence: picking up after a restart

```bash
./bin/example-agent        # new session
./bin/example-agent -c     # resume the last session
```

- After every turn, the whole history except the system prompt is written to `.agent/session.json` (written to a temporary file and renamed, so an interrupted write never corrupts it).
- `-c` reads the history back and places it after the **current** system prompt, so prompt changes and new long-term memories take effect. The last few messages are shown so you can see where you left off.
- Session persistence keeps the full conversation (for finishing an unfinished task); long-term memory keeps distilled facts (for preferences across tasks). The two are independent.

### What's inside `session.json`

`session.json` is a JSON array of Chat Completions messages. It uses three roles:

| role | What it is |
| --- | --- |
| `user` | What you typed |
| `assistant` | The model's reply. Either a request to call tools (it carries `tool_calls`) or a final answer (it carries `content`) |
| `tool` | The result of running one tool, matched to its call by `tool_call_id` |

Each turn follows the same pattern. A task that needs several tool calls repeats the middle pair until the model gives its answer:

```
user → assistant(tool_calls) → tool → … → assistant(answer)
```

A fourth role, `system` (the system prompt), is deliberately **not** saved. On `-c`, the history is placed after the current system prompt plus the latest long-term memory. So the model actually receives `system` + every message in the file.

## Known limitations

- A symlink inside the workspace that points outside it lets the model read files outside the workspace.
- Only one session is kept: after starting without `-c` and finishing one turn, the previous `session.json` is overwritten.
- `session.json` contains file contents the agent read; don't commit it (`.agent/` is in `.gitignore`).
- History only grows. Ollama's default context is 4096 tokens, and anything beyond it is silently cut off.
- Long-term memory is append-only, with no delete tool; fix mistakes by editing `.agent/memory.md` by hand. All memories go into the system prompt, so many entries use up context.
- `remember` needs no human confirmation: misleading text inside a file could trick the model into saving a false memory (the prompt warns the model, but that is not a complete defense).
- Small models, especially small local ones, vary widely at tool calling: they may send malformed arguments or not call tools at all.

## Next steps

1. Add a `forget` tool for long-term memory, or let the model consolidate memories when there are too many.
2. Truncate or summarize the history when it gets too long.
