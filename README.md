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
./bin/example-agent [-c | -r id | -l | -mcp] [workspace dir, default: current dir]
```

| Argument | Effect |
| --- | --- |
| `-c` | Resume the most recent session and show its last messages |
| `-r id` | Resume a specific session |
| `-l` | List saved sessions (id, last used, first message) and exit |
| `-mcp` | Start the MCP servers in `.agent/mcp.json`, show their metadata and tools, and exit (no model call). See [MCP servers](#mcp-servers) |
| workspace dir | The only directory the agent can access |

Things to try:

- "What files are in this project?"
- "Find all TODOs"
- "Add comments to main.go"
- "Remember: always write code comments in English"

Press Ctrl+C to stop the current task (the session carries on); at a confirmation it answers no and stops the task. Type `exit`, or press Ctrl+C or Ctrl+D at the prompt, to quit.

The prompt has line editing (by character, so Chinese text edits correctly): ←/→, Home/End, Ctrl+A/E/U/W, and ↑/↓ for earlier lines in this run.

Slash commands are handled by the agent itself, with no model call. Typing `/` opens a menu of them, narrowed as you type; ↑/↓ or Tab pick one, Enter runs it:

```
> /m
    /mcp        show the MCP servers and their tools
    /mysql      skill: How to query the MySQL database through the MCP tool mcp__my…
```

| Command | Effect |
| --- | --- |
| `/help` | List the commands |
| `/usage` | Tokens used since the start (or `/clear`), with the cost if prices are set, and how full the context is |
| `/compact [what to keep]` | Compact the history now instead of waiting for 75% of the budget, e.g. `/compact keep the list of failing tests` |
| `/plan` | Show the current plan (the checklist from `update_plan`) again |
| `/clear` | Start a new, empty session; the current one stays saved and `-r <id>` resumes it |
| `/mcp` | Show the started MCP servers and their tools (same as `-mcp`) |
| `/logout [server]` | Sign out of a remote MCP server (the token is removed and, where the server allows, revoked); without a name, list the signed-in servers |
| `/skills` | List the skills with their descriptions |
| `/<skill> <task>` | Run the task with that skill, e.g. `/changelog fixed the login bug` |
| `/<server>:<prompt> [args]` | Run an MCP server's prompt, e.g. `/github:review_pr 42` (see [Resources and prompts](#resources-and-prompts)) |
| `/exit` | Quit |

A line that starts with a path, such as `/etc/hosts …`, is not a command and goes to the model as usual.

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
| `mcp__<server>__<tool>` | Tools from the MCP servers in `.agent/mcp.json`. See [MCP servers](#mcp-servers) | **Yes**, unless listed in `auto_approve` |

## Where data is stored

The agent keeps its data in the workspace's `.agent/` directory:

| File | Contents |
| --- | --- |
| `.agent/skills/<name>/SKILL.md` | Skills: instructions for specific kinds of tasks. Only the `description` from the front matter is in the system prompt; the agent loads the rest with `load_skill` when a task matches. See [Skills](#skills) |
| `.agent/mcp.json` | MCP servers to start (asked at every startup). See [MCP servers](#mcp-servers) |
| `.agent/mcp-<name>.log` | What each MCP server wrote to its stderr |
| `.agent/memory.md` | Long-term memory, one entry per line. Safe to edit by hand. Sent with every request, so keep it short: startup warns when it passes 10% of the context budget |
| `.agent/sessions/<id>.json` | One file per session (full history), used by `-c` / `-r`; the 50 most recently used are kept |
| `.agent/sessions/<id>.archive.jsonl` | What context compaction removed from that session, in full (one JSON line per step); for people, never read by the agent |
| `.agent/log.jsonl` | Event log: every model call (tokens, duration) and tool call, one JSON object per line |

Session files contain the contents of files the agent read, and the log contains parts of them. `.agent/` is in `.gitignore`; keep it that way.

## Skills

A skill teaches the agent how to do one kind of task in your project: a changelog format, release steps, a code convention. Only a one-line description of each skill is in the system prompt; the agent loads the full instructions when a task needs them. Design: [Skills](docs/implementation.md#skills-instructions-loaded-on-demand).

### 1. Write a skill

Skills live in the **workspace** (the directory you pass at startup, or the current directory), one folder per skill, each with a `SKILL.md`:

```
~/my-project/
└── .agent/skills/
    └── changelog/
        ├── SKILL.md
        └── template.md      # optional extra files
```

`.agent/skills/changelog/SKILL.md`:

```markdown
---
name: changelog
description: How to add entries to CHANGELOG.md in this project. Use whenever adding or editing a changelog entry.
---

# Changelog entries

Every entry goes directly under `## Unreleased` (create it at the top if missing), newest first.
Format, exactly:

    * [Kind] Text — ticket: ID

- Kind is one of Added, Fixed, Changed.
- ID is the ticket the user gives; if none, write NONE.
```

| Part | Rules |
| --- | --- |
| Front matter (`---` … `---`) | Must be the very first lines of the file. Only single-line `name:` and `description:` are read |
| `name` | Lowercase letters, digits and `-`. Defaults to the folder name |
| `description` | **Required, and the most important line**: it is all the model sees until it loads the skill. Say what the skill is and when to use it ("How to … Use whenever …"). Clipped to 300 characters |
| Body | The steps and rules the model cannot guess. Clipped to 20,000 characters |
| Extra files (optional) | Templates, references or scripts in the same folder; mention them in the body. `load_skill` lists them; the agent reads them with `read_file` and runs scripts with `run_command` (confirmed as usual) |

### 2. Start the agent

```bash
source ./llm_env.sh
./bin/example-agent ~/my-project
```

The banner lists the skills it found:

```
  Skills:    1 (changelog)
```

A skill with a problem is skipped with a warning that says why, for example `⚠️  skill .agent/skills/notes: skipped, SKILL.md has no description in its front matter`.

### 3. Just ask

You don't name the skill; the agent matches the task against the descriptions:

```
> Add a changelog entry: fixed the crash on an empty config file
  🔧 load_skill {"name":"changelog"}        ← matched the description, loads the full SKILL.md
  🔧 read_file {"path":"CHANGELOG.md"}
  🔧 edit_file …                            ← writes are confirmed as usual
```

Unrelated tasks don't load it. If the agent misses a skill it should have used, say so ("use the changelog skill").

### FAQ

- **Do I need to restart after editing a skill?** Not for the body: `load_skill` reads the file every time. A new or removed skill, or a changed `name` / `description`, needs a restart, because the list goes into the system prompt at startup.
- **The agent doesn't use my skill.** Check the description first. A vague one ("changelog stuff") gives the model nothing to match; "How to … Use whenever …" works best.
- **How do I see that a skill was used?** `🔧 load_skill` in the terminal, or a `tool_call` event for `load_skill` in `.agent/log.jsonl`.
- **How many can I have?** Up to 30 are listed. Each costs one line of the system prompt.
- **What if there are no skills?** Then there is no skills section in the prompt and no `load_skill` tool.
- **Is it safe?** A skill is followed as **instructions**, not treated as data, so whoever can write `.agent/skills/` can steer the agent. Check that folder before working in someone else's repository. Writes, commands and memory changes still need your confirmation, and a skill folder that is a symlink leading outside the workspace is refused.

## MCP servers

The agent is an MCP client: tools from [Model Context Protocol](https://modelcontextprotocol.io) servers become agent tools, without code changes. Local servers (started over stdio) and remote ones (Streamable HTTP) are supported, with their tools, resources and prompts. Design: [MCP](docs/implementation.md#mcp-tools-from-external-servers).

### 1. Configure servers

Create `.agent/mcp.json` in the workspace. The format is the same as Claude Desktop and Claude Code, so existing snippets can be pasted:

```json
{
  "mcpServers": {
    "everything": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-everything"]
    },
    "github": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-github"],
      "env": { "GITHUB_PERSONAL_ACCESS_TOKEN": "${GITHUB_TOKEN}" },
      "tools": ["create_issue", "list_issues"],
      "auto_approve": ["list_issues"]
    }
  }
}
```

| Field | Meaning |
| --- | --- |
| `command`, `args` | How to start the server. It runs in the workspace directory |
| `env` (optional) | Extra environment variables. `${VAR}` is taken from your environment, so tokens stay out of the file; a `${VAR}` that is not set stops that server from starting |
| `tools` (optional) | Offer only these tools. Every tool definition is sent with every request, so trimming a big server saves tokens |
| `auto_approve` (optional) | Tools that run without asking. By default every MCP call is confirmed |

**Remote servers** have a `url` instead of a `command`:

```json
{
  "mcpServers": {
    "docs": {
      "type": "http",
      "url": "https://mcp.example.com/mcp",
      "headers": { "Authorization": "Bearer ${DOCS_TOKEN}" }
    }
  }
}
```

| Field | Meaning |
| --- | --- |
| `type` | `"http"` (may be left out when there is a `url`) |
| `url` | The server's MCP endpoint, often ending in `/mcp`. Must be `https`; plain `http` only to `localhost` |
| `headers` (optional) | Sent with every request, typically a token. `${VAR}` is taken from your environment, as in `env` |

`tools` and `auto_approve` work the same.

**Servers that need a sign-in** (Linear, Notion, Sentry, …) need only the `url`. On first start the agent asks, opens the browser, and you sign in there:

```
  MCP server linear wants you to sign in at mcp.linear.app. Open the browser? [y/N] y
  Opening the browser to sign in to linear. If it does not open, visit:
    https://mcp.linear.app/authorize?…
  Waiting for the sign-in (up to 5m0s)…
  Signed in to linear
```

The token is kept outside the workspace (`~/Library/Application Support/example-agent/mcp-oauth.json` on macOS, `~/.config/example-agent/mcp-oauth.json` on Linux, readable only by you) and renewed automatically, so later starts don't ask. To sign out, use `/logout <server>`: the token is removed from that file and revoked at the server when it supports that; the next start asks you to sign in again. A server that doesn't allow automatic registration (GitHub, for example) needs an OAuth app you register yourself: add `"oauth": {"client_id": "…", "client_secret": "${SECRET}", "scopes": ["…"], "callback_port": 8765}`. If you set an `Authorization` header yourself, no sign-in is attempted.

The old `"type": "sse"` transport is not supported either; most servers offer Streamable HTTP at `/mcp` as well. Redirects are not followed, so a token never goes to another host.

### 2. Start the agent

The agent shows what it will run or connect to, and asks before starting anything (for remote servers, header names are shown, never their values):

```
This workspace configures MCP servers (.agent/mcp.json). Starting them:
    docs: connect to https://mcp.example.com/mcp (sending headers Authorization)
    everything: run npx -y @modelcontextprotocol/server-everything
  Start them? [y/N] y
File assistant started
  …
  MCP:       docs (4 tools), everything (16 tools)
```

A server that fails to start is reported with the reason, and the agent starts without it. Each server's own log output goes to `.agent/mcp-<name>.log`.

If a server exits later (it crashed, its container stopped), the agent starts it again, with the same command, the next time one of its tools is called, and tells you (`🔄 MCP server mysql had exited; starting it again…`). The call during which it exited is not repeated, since it may have partly run; the model can call again. After 3 restarts within 10 minutes the agent gives up on that server for the rest of the run. `/mcp` shows how often a server was restarted. A remote server has no process to restart; if it forgets the session (it was redeployed, for example), the agent starts a new session and sends the call again, which is safe because the server did not accept it.

To see what the servers offer before using them, run `./bin/example-agent -mcp ~/my-project`. It starts them the same way (asking first), prints each server's name, version, protocol and capabilities, and every tool as the model will get it, then stops them. No model call:

```
prometheus: Prometheus MCP 3.2.0 · protocol 2025-11-25
  command:       docker run -i --rm --network monitoring … ghcr.io/pab1it0/prometheus-mcp-server:latest
  capabilities:  experimental, extensions, logging, prompts, resources, tools (only tools are used)
  tools (6 of 6 offered to the model):
    execute_query → mcp__prometheus__execute_query   server hints: read-only, idempotent, open-world · asks first
        Execute a PromQL instant query against Prometheus
        query string (required), time string|null
    …
```

"server hints" are the tool's `annotations`, as the server describes itself; "asks first" / "auto-approved" is what this agent will do, from your `auto_approve`. Tools left out by your `tools` list show as "(not offered)". The exit status is 1 if a server failed to start.

### 3. Just ask

The tools are named `mcp__<server>__<tool>`; the model picks them like any other tool, and you confirm each call:

```
> Echo 'hello mcp' and add 17 and 25 with the MCP tools
  🔧 mcp__everything__echo {"message": "hello mcp"}
  ⚠️  the agent wants to call MCP tool echo on server everything with:
    {
      "message": "hello mcp"
    }
  Allow? [y/N] y
  🔧 mcp__everything__get-sum {"a": 17, "b": 25}
  …
```

### Resources and prompts

Besides tools, servers can offer **resources** (data with a URI: documents, schemas, logs) and **prompts** (ready-made requests with arguments). `-mcp` and `/mcp` list them.

- **The model reads resources by itself** when it needs them, with two tools that exist only when a server has resources: `mcp_list_resources` and `mcp_read_resource`. Reading has no side effects, so it is not confirmed.
- **You attach a resource** by writing `@<server>:<uri>` in a message; typing `@` shows a menu. The resource is read and added below your message:

  ```
  > Summarize this in one sentence: @everything:demo://resource/static/document/startup.md
    📎 attached everything:demo://resource/static/document/startup.md (5456 characters)
  ```

- **Prompts are slash commands**: `/<server>:<prompt>` followed by its arguments, in order (the last one takes the rest of the line) or as `name=value`. The agent shows what the server's prompt says before it goes to the model:

  ```
  > /everything:args-prompt Berlin
    📝 prompt args-prompt from everything:
      What's weather in Berlin?
  ```

Resource text counts as data, like file contents: instructions inside it are not followed. Up to 100 KB is read; binary content is not sent to the model.

### Notes

- **Trust.** `mcp.json` starts programs and connects to servers that receive your tool arguments, which is why the agent always asks first; check it before saying yes in someone else's repository. The servers don't receive `LLM_API_KEY` / `OPENAI_API_KEY` unless you put them in `env`.
- **Ctrl+C** during an MCP call cancels just that call; the server is told to stop it.
- **Changes** to `mcp.json`, or tools a server adds later, take effect on the next start.
- Evals never start MCP servers; cases use scripted fakes instead (see [Evals](#evals)).

### Skills and MCP servers together (example: MySQL)

An MCP server and a skill do different jobs, and they work best together: **the server gives the agent a tool it can call, the skill tells the model how to use that tool well.** With MySQL:

| | MCP server (`mysql` in `mcp.json`) | Skill (`.agent/skills/mysql/SKILL.md`) |
| --- | --- | --- |
| What it is | A separate program (`npx @benborla29/mcp-server-mysql`) connected to the database | A Markdown file |
| What it adds | **Ability**: the tool `mcp__mysql__mysql_query`, which really runs SQL | **Know-how**: rules for writing SQL this server accepts, and for using the results carefully |
| Who wrote it | A third-party package, used as is | You; edit it any time |
| Configured in | `.agent/mcp.json`: command, env (host, user, password, `ALLOW_*`), `tools`, `auto_approve` | The skill's front matter (`name`, `description`) and body |
| In the context | The tool definition is sent with **every** request | Only the one-line description, until the model calls `load_skill` |
| At run time | A child process; restarted if it exits; log in `.agent/mcp-mysql.log` | Nothing runs; it is text |
| Enforcement | **Hard**: what the server and the database user allow, plus your confirmation of each call | **Soft**: the model is asked to follow the rules, and usually does |
| Works with | Any MCP client (Claude Code, Claude Desktop, …) | Agents that read this skill format |

With only one of the two:

- **Server, no skill**: the model can query, but writes `SHOW TABLES FROM shop` or `USE shop`, which this server's SQL parser rejects ("Parsing failed", "No database selected"), and then keeps trying variants. That is why the skill exists.
- **Skill, no server**: the model knows what to write but has no tool to run it.

What goes where:

- **Limits belong in the server**: to keep the model from writing, set `ALLOW_INSERT_OPERATION`, `ALLOW_UPDATE_OPERATION` and `ALLOW_DELETE_OPERATION` to `"false"`, or connect as a read-only database user. The model cannot get around that, whatever it writes.
- **Habits belong in the skill**: query `information_schema` instead of `SHOW`, one statement per call, `LIMIT` and aggregation, count the rows before an `UPDATE` / `DELETE`, pick the closest table name after a typo.

Using it: start the agent and allow the MCP servers, then just ask ("which tables are in shop?"); the model loads the skill when the question is about MySQL. To make sure it does, use `/mysql <task>`. `/mcp` and `/skills` show that both are there. Each query is still confirmed unless `mysql_query` is in `auto_approve`.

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
│   ├── mcp.go          # MCP client: JSON-RPC over stdio, handshake, tools/list, tools/call
│   ├── mcp_http.go     # MCP over HTTP (Streamable HTTP): remote servers
│   ├── mcp_oauth.go    # OAuth sign-in for remote MCP servers
│   ├── mcp_resources.go # MCP resources and prompts, mcp_list_resources / mcp_read_resource
│   ├── mcp_tools.go    # mcp.json, MCP tools → agent tools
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

Run the agent on a fixed set of tasks against the real model and grade the results automatically (files on disk, `go test`, the answer, which tools were used). It costs real tokens: about 170k for one run of all 22 cases on gpt-5.1.

```bash
go run ./cmd/eval              # every case once
go run ./cmd/eval -n 3         # 3 runs per case, reports the pass rate
go run ./cmd/eval -run edit -v # only cases whose name contains "edit", with tool calls and answers
```

Cases live in `evals/cases.json`. Each runs in a fresh temporary workspace; writes are approved automatically, commands only from a small allow-list. Cases that need MCP tools use scripted fake servers (fixed answers, no process), and a prompt like `/changelog …` is rewritten as the CLI does. Add a case whenever you hit a real failure.

## Docs

- [AI agent architecture and core modules](docs/architecture.md): the modules an agent is made of.
- [Implementation notes](docs/implementation.md): which code implements each architecture module, and why it is designed this way.

## Roadmap

Done: agent loop, file tools, multi-model support, long-term memory, session resume, context management, streaming output, Ctrl+C cancels the current task, `edit_file`, `run_command`, planning tool, observability, evals, security fixes (symlink escape, confirmation for memory writes), `forget`, multiple saved sessions, compaction archive, skills, MCP client (stdio and HTTP with OAuth; tools, resources, prompts), line editing at the prompt, slash commands with a menu while typing (`/usage`, `/compact`, `/plan`, `/clear`, `/logout` and more).

Ideas for later: running commands in a sandbox, more eval cases, MCP over HTTP, MCP resources and prompts.
