# Go 版文件助手 Agent：实现说明

一个用 Go 写的命令行 AI agent：用自然语言让它查看、搜索、修改工作区里的文件。它采用手写 agent 循环，模型调用使用 **OpenAI Chat Completions 格式**（`openai-go` v3 SDK）。这个格式是事实上的行业标准，所以通过环境变量就能切换到 OpenAI、DeepSeek、通义千问、Kimi、本地 Ollama 等兼容服务。

当前状态：`go build`、`go vet` 通过；单元测试覆盖了 4 个工具，以及用假服务端模拟的完整工具调用循环。尚未接真实模型跑过对话。

## 目录结构

```
example-agent/
├── go.mod
├── main.go             # 命令行入口：读取配置、多轮对话 REPL、写文件前确认
├── bin/example-agent   # go build 产物
├── agent/
│   ├── agent.go        # Agent 循环（核心）
│   ├── tools.go        # 4 个工具 + 工作区路径限制
│   ├── memory.go       # 长期记忆：remember / recall 工具 + 启动时加载
│   ├── session.go      # 会话持久化：保存 / 恢复对话历史
│   ├── prompt.go       # 系统提示词
│   ├── tools_test.go   # 工具测试
│   ├── memory_test.go  # 长期记忆测试
│   ├── session_test.go # 会话持久化测试
│   └── agent_test.go   # 用假 Chat Completions 服务测试完整循环
└── docs/
```

## 配置：切换模型服务

| 环境变量 | 作用 | 默认值 |
| --- | --- | --- |
| `LLM_BASE_URL` | 兼容接口地址 | `https://api.openai.com/v1` |
| `LLM_API_KEY` | API key | 未设置时使用 `OPENAI_API_KEY` |
| `LLM_MODEL` | 模型名 | `gpt-5.5` |

常见服务的接口地址（模型名和地址可能变化，以各家官方文档为准；模型必须支持工具调用）：

| 服务 | `LLM_BASE_URL` |
| --- | --- |
| OpenAI | `https://api.openai.com/v1` |
| DeepSeek | `https://api.deepseek.com/v1` |
| 通义千问（阿里云百炼） | `https://dashscope.aliyuncs.com/compatible-mode/v1` |
| Kimi（Moonshot） | `https://api.moonshot.cn/v1` |
| Ollama（本地，免费） | `http://localhost:11434/v1` |

## 运行

```bash
go build -o bin/example-agent .

# OpenAI
LLM_API_KEY=sk-... ./bin/example-agent [工作区目录]

# 本地 Ollama（先安装 Ollama 并拉取一个支持工具调用的模型，如 qwen3）
ollama pull qwen3
LLM_BASE_URL=http://localhost:11434/v1 LLM_API_KEY=ollama LLM_MODEL=qwen3 ./bin/example-agent
```

启动时会打印当前使用的模型和接口地址。可以试试：「这个项目有哪些文件？」「找出所有 TODO」「给 main.go 加上注释」。

运行测试（不需要 API key）：`go test ./...`

## 模块与架构的对应关系

| 架构模块 | 代码位置 | 说明 |
| --- | --- | --- |
| 模型 (LLM) | `main.go` 的配置 | 由 `LLM_BASE_URL` + `LLM_MODEL` 决定 |
| Agent 循环 | `agent/agent.go` 的 `Run` | 调用模型 → 检查 `tool_calls` → 执行工具 → 回传结果 |
| 工具系统 | `agent/tools.go` | `list_files` / `read_file` / `search` / `write_file` |
| 系统提示词 | `agent/prompt.go` | 历史里的第一条 `system` 消息 |
| 上下文与记忆 | `Agent.messages` | 短期记忆：本地保存完整对话历史，每轮全部发送 |
| 会话持久化 | `agent/session.go` | 每轮对话后把历史存到 `.agent/session.json`，`-c` 启动时恢复 |
| 长期记忆 | `agent/memory.go` | 工作区的 `.agent/memory.md`，启动时拼进系统提示词，模型用 `remember` / `recall` 读写 |
| 权限与安全 | `Workspace.resolve`、`Tool.NeedsConfirm` | 路径限制在工作区内；写文件前人工确认 |
| 可观测性 | `Agent.OnToolCall` | 每次工具调用打印一行 🔧 |

## Agent 循环（`agent/agent.go` 的 `Run`）

1. 把用户消息追加到 `messages`。
2. 调用 `client.Chat.Completions.New`，发送完整历史和工具定义。
3. 把模型回复（`msg.ToParam()`，包含 `tool_calls`）追加到历史。
4. 有 `refusal` 或 `finish_reason == "length"` 时给出提示并结束。
5. 回复里没有 `tool_calls` 就说明任务完成，返回 `msg.Content`。这里不只看 `finish_reason == "tool_calls"`，因为部分兼容接口带工具调用时也返回 `"stop"`。
6. 每个工具调用执行后，结果作为一条单独的 `role: tool` 消息追加（用 `tool_call_id` 对应），回到第 2 步。

## 为可移植性做的取舍

- 请求只带 `model`、`messages`、`tools` 三个基础参数。没有设置 `reasoning_effort`、`max_completion_tokens` 等参数，因为部分兼容接口不认识它们会报错。
- 工具定义不设置 `strict`：strict 模式要求所有参数必填，且不是所有兼容接口都支持。
- 工具出错时把"错误: ..."写进结果文本，因为 Chat Completions 没有 `is_error` 字段。
- 历史保存在本地，不依赖服务端存储，换哪家服务行为都一致。

## 工具一览

| 工具 | 参数 | 作用 | 需要确认 |
| --- | --- | --- | --- |
| `list_files` | `path`（可选） | 列出目录内容，不递归，目录以 `/` 结尾 | 否 |
| `read_file` | `path` | 读取文本文件，上限 100KB | 否 |
| `search` | `query`，`path`（可选） | 搜索包含字符串的行，最多 100 条，跳过隐藏目录 | 否 |
| `write_file` | `path`，`content` | 写入完整内容，必要时创建目录 | 是 |
| `remember` | `fact` | 向长期记忆追加一条事实（单行，最多 300 字，自动去重） | 否 |
| `recall` | `query`（可选） | 按关键词查找长期记忆，不给关键词时返回全部 | 否 |

## 已知限制

- 工作区内如果有指向外部的符号链接，模型可以顺着它读到工作区外的文件。
- 只保存一个会话：不带 `-c` 启动并聊了一轮后，上次的 `session.json` 会被新会话覆盖。
- `session.json` 里有读过的文件内容，不要提交到 git（把 `.agent/` 加进 `.gitignore`）。
- 恢复的历史会越来越长，Ollama 默认上下文只有 4096，超出部分会被静默截断。
- 长期记忆只能追加，没有删除工具；记错了需要手动编辑 `.agent/memory.md`。记忆整个拼进系统提示词，条目很多时会占用上下文。
- `remember` 不需要人工确认：如果文件里藏着诱导性文字，模型可能被骗写入错误记忆（提示词里已提醒模型，但不能完全防住）。
- 对话很长时没有做截断或摘要，可能超出模型的上下文长度。
- 小模型（尤其是本地小模型）的工具调用能力差异很大，可能出现参数格式错误或不调用工具。

## 下一步

1. 安装 Ollama 免费跑通，再换成云端模型对比效果。
2. 给长期记忆加 `forget` 工具，或在记忆过多时让模型整理合并。
3. 历史过长时做截断或摘要。

## 长期记忆是怎么工作的

```
启动 ──读取 .agent/memory.md──▶ 拼进系统提示词的 <memory> 段 ──▶ 模型一开始就"记得"
对话中 ──用户："记住我喜欢中文注释"──▶ 模型调用 remember ──▶ 追加一行到 memory.md
下次启动 ──同一文件再次加载──▶ 新会话里也生效
```

记什么、什么时候记，由模型根据系统提示词里的规则自己判断：用户明确要求的事、稳定的偏好、项目约定；不记临时信息和密钥。文件格式是每行一条：

```
- [2026-12-04] 用户希望注释使用中文
```

试试：先说「记住：以后给代码加注释都用中文」，`exit` 退出后重新启动，问「你记得我的哪些偏好？」。

## 会话持久化：中断后接着聊

```bash
./bin/example-agent        # 新会话
./bin/example-agent -c     # 继续上次的会话
```

- 每轮对话结束后，把除系统提示词以外的全部历史写入 `.agent/session.json`（先写临时文件再改名，中途中断不会写坏）。
- `-c` 启动时读回历史，接在**当前**系统提示词后面，所以改过的提示词和新的长期记忆都会生效。
- 会话持久化保存的是完整对话（适合接着做没做完的任务）；长期记忆保存的是提炼出的事实（适合跨任务的偏好）。两者独立。
