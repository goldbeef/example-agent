# example-agent

A command-line AI agent written in Go, built to learn agent development. Ask it in plain language to view, search and edit files in a workspace.

- **Streaming**: replies appear as they are generated.
- **Observability**: token usage after every task, and a JSON Lines log of every model and tool call.
- **Hand-written agent loop**: no agent framework; the core is `Run` in `agent/agent.go`, about 50 lines.
- **OpenAI-compatible API**: uses the Chat Completions format. Environment variables switch it to OpenAI, DeepSeek, Qwen, Kimi or a free local Ollama model.
- **Memory**:
  - Short-term: the history of the current conversation, compacted automatically when it gets too long.
  - Long-term: facts the model saves, removes and looks up with `remember` / `forget` / `recall`, kept across sessions.
  - Sessions: every conversation is saved; `-c` continues the latest, `-l` / `-r` list and pick older ones.
- **Safety**: file tools only reach files inside the workspace (symlinks pointing outside are refused); every write, every command and every long-term memory needs your confirmation.

## Quick start

Requires Go 1.27+.

```bash
go build -o bin/example-agent .
```

### With local Ollama (free, no API key)

```bash
ollama pull qwen3:4b       # pick a model that supports tool calling
NO_PROXY=localhost LLM_BASE_URL=http://localhost:11434/v1 LLM_API_KEY=ollama LLM_MODEL=qwen3:4b ./bin/example-agent
```

Ollama's default context is only 4096 tokens, and longer conversations are silently cut off. Start it with a larger context instead: `OLLAMA_CONTEXT_LENGTH=16384 ollama serve`.

### With OpenAI

```bash
export LLM_API_KEY=sk-...   # never put the key in code or commit it
./bin/example-agent
```

### Usage

```bash
./bin/example-agent [-c | -r id | -l] [workspace dir, default: current dir]
```

| Argument | Effect |
| --- | --- |
| `-c` | Resume the most recent session and show its last messages |
| `-r id` | Resume a specific session |
| `-l` | List saved sessions (id, last used, first message) and exit |
| workspace dir | The only directory the agent can access |

Things to try:

- "What files are in this project?"
- "Find all TODOs"
- "Add comments to main.go"
- "Remember: always write code comments in English"

Press Ctrl+C to stop the current task (the session carries on). Type `exit`, or press Ctrl+C at the prompt, to quit.

## Configuration

| Variable | Purpose | Default |
| --- | --- | --- |
| `LLM_BASE_URL` | Compatible API base URL | `https://api.openai.com/v1` |
| `LLM_API_KEY` | API key | Falls back to `OPENAI_API_KEY` |
| `LLM_MODEL` | Model name | `gpt-5.1` |
| `LLM_PRICE_INPUT`, `LLM_PRICE_OUTPUT`, `LLM_PRICE_CACHED` | Optional prices in USD per million tokens; when set, the usage line shows the cost. Check your provider's current prices | not set |
| `LLM_CONTEXT_TOKENS` | Token budget for the history; it is compacted at 75% of it. With Ollama, set it to match `OLLAMA_CONTEXT_LENGTH` | `32000` |

| Service | `LLM_BASE_URL` |
| --- | --- |
| OpenAI | `https://api.openai.com/v1` |
| DeepSeek | `https://api.deepseek.com/v1` |
| Qwen (Alibaba Cloud Model Studio) | `https://dashscope.aliyuncs.com/compatible-mode/v1` |
| Kimi (Moonshot) | `https://api.moonshot.cn/v1` |
| Ollama (local) | `http://localhost:11434/v1` |

URLs and model names change; check each provider's docs. The model must support tool calling.

## Tools

| Tool | What it does | Needs confirmation |
| --- | --- | --- |
| `list_files` | Lists a directory | No |
| `read_file` | Reads a text file (up to 100KB) | No |
| `search` | Finds lines containing a string | No |
| `write_file` | Writes a file's full content (new files, full rewrites) | **Yes** |
| `edit_file` | Replaces one exact, unique piece of text in a file; the confirmation shows only the change | **Yes** |
| `run_command` | Runs a shell command in the workspace (e.g. `go test ./...`); 60s timeout, API keys removed from its environment | **Yes, every command** |
| `update_plan` | Writes the task's step list, shown as a checklist that updates as the agent works | No |
| `remember` | Saves a long-term memory | **Yes** |
| `forget` | Removes one long-term memory entry (the confirmation shows exactly which) | **Yes** |
| `recall` | Looks up long-term memory | No |
| `load_skill` | Loads the full instructions of a skill from `.agent/skills/` (only offered when there are skills) | No |

## Where data is stored

The agent keeps its data in the workspace's `.agent/` directory:

| File | Contents |
| --- | --- |
| `.agent/skills/<name>/SKILL.md` | Skills: instructions for specific kinds of tasks. Only the `description` from the front matter is in the system prompt; the agent loads the rest with `load_skill` when a task matches. See [Skills](#skills) |
| `.agent/memory.md` | Long-term memory, one entry per line. Safe to edit by hand. Sent with every request, so keep it short: startup warns when it passes 10% of the context budget |
| `.agent/sessions/<id>.json` | One file per session (full history), used by `-c` / `-r`; the 50 most recently used are kept |
| `.agent/sessions/<id>.archive.jsonl` | What context compaction removed from that session, in full (one JSON line per step); for people, never read by the agent |
| `.agent/log.jsonl` | Event log: every model call (tokens, duration) and tool call, one JSON object per line |

Session files contain the contents of files the agent read, and the log contains parts of them. `.agent/` is in `.gitignore`; keep it that way.

## Skills

A skill teaches the agent how to do one kind of task in your project. Create a folder with a `SKILL.md`:

```markdown
<!-- .agent/skills/changelog/SKILL.md -->
---
name: changelog
description: How to add entries to CHANGELOG.md in this project. Use whenever adding or editing a changelog entry.
---

Every entry goes under `## Unreleased`, formatted exactly as `* [Kind] Text — ticket: ID` …
```

At startup only the `description` goes into the system prompt (`Skills: 1 (changelog)` in the banner). When a task matches, the agent calls `load_skill` to read the full file, then follows it. Extra files in the folder (templates, references, scripts) are listed for it to read when needed. A skill is followed as instructions, so check `.agent/skills/` before using a repository from someone else.

## Project layout

```
├── main.go             # CLI entry point: config, REPL, write confirmation, session save/resume
├── agent/
│   ├── agent.go        # The agent loop (the core)
│   ├── tools.go        # File tools + workspace path restriction
│   ├── command.go      # run_command: shell commands, confirmed, with timeout
│   ├── memory.go       # Long-term memory
│   ├── plan.go         # update_plan: the task checklist
│   ├── skills.go       # Skills: list descriptions, load_skill on demand
│   ├── session.go      # Session persistence
│   ├── context.go      # Context management: elide old tool outputs, summarize old turns
│   ├── observe.go      # Token usage and the JSON Lines event log
│   ├── prompt.go       # System prompt
│   └── *_test.go       # Tests (a fake server stands in for the model; no API key needed)
├── cmd/eval/           # Eval runner
├── evals/cases.json    # Eval tasks and their checks
└── docs/
    ├── architecture.md     # Agent architecture concepts
    └── implementation.md   # How this project implements them
```

## Tests

```bash
go test ./...
```

## Evals

Run the agent on a fixed set of tasks against the real model and grade the results automatically (files on disk, `go test`, the answer, which tools were used). It costs real tokens: about 110k for one run of all 14 cases on gpt-5.1.

```bash
go run ./cmd/eval              # every case once
go run ./cmd/eval -n 3         # 3 runs per case, reports the pass rate
go run ./cmd/eval -run edit -v # only cases whose name contains "edit", with tool calls and answers
```

Cases live in `evals/cases.json`. Each runs in a fresh temporary workspace; writes are approved automatically, commands only from a small allow-list. Add a case whenever you hit a real failure.

## Docs

- [AI agent architecture and core modules](docs/architecture.md): the modules an agent is made of.
- [Implementation notes](docs/implementation.md): which code implements each architecture module, and why it is designed this way.

## Roadmap

Done: agent loop, file tools, multi-model support, long-term memory, session resume, context management, streaming output, Ctrl+C cancels the current task, `edit_file`, `run_command`, planning tool, observability, evals, security fixes (symlink escape, confirmation for memory writes), `forget`, multiple saved sessions.

Ideas for later: running commands in a sandbox, more eval cases.
