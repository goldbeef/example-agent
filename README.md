# example-agent

一个用 Go 写的命令行 AI agent，用来学习 agent 开发。用自然语言让它查看、搜索、修改工作区里的文件。

- **手写 agent 循环**：不依赖 agent 框架，核心逻辑在 `agent/agent.go` 的 `Run`，约 50 行。
- **OpenAI 兼容接口**：使用 Chat Completions 格式。通过环境变量可以切换到 OpenAI、DeepSeek、通义千问、Kimi，或本地免费的 Ollama。
- **记忆**：
  - 短期记忆：本次对话的完整历史。
  - 长期记忆：模型用 `remember` / `recall` 读写的事实，跨会话保留。
  - 会话恢复：用 `-c` 继续上次的对话。
- **安全**：只能访问工作区内的文件；写文件前需要人工确认。

## 快速开始

需要 Go 1.27+。

```bash
go build -o bin/example-agent .
```

### 用本地 Ollama（免费，不需要 API key）

```bash
ollama pull qwen3:4b       # 选一个支持工具调用的模型
NO_PROXY=localhost LLM_BASE_URL=http://localhost:11434/v1 LLM_API_KEY=ollama LLM_MODEL=qwen3:4b ./bin/example-agent
```

Ollama 默认上下文只有 4096 token，对话一长就会被静默截断。建议这样启动：`OLLAMA_CONTEXT_LENGTH=16384 ollama serve`。

### 用 OpenAI

```bash
export LLM_API_KEY=sk-...   # 不要把 key 写进代码或提交到仓库
./bin/example-agent
```

### 用法

```bash
./bin/example-agent [-c] [工作区目录，默认当前目录]
```

| 参数 | 作用 |
| --- | --- |
| `-c` | 继续上次的会话，启动时显示最近几条消息 |
| 工作区目录 | agent 只能访问这个目录里的文件 |

可以试试这些输入：

- 「这个项目有哪些文件？」
- 「找出所有 TODO」
- 「给 main.go 加上注释」
- 「记住：以后注释都用中文」

输入 `exit` 退出。

## 配置

| 环境变量 | 作用 | 默认值 |
| --- | --- | --- |
| `LLM_BASE_URL` | 兼容接口地址 | `https://api.openai.com/v1` |
| `LLM_API_KEY` | API key | 未设置时使用 `OPENAI_API_KEY` |
| `LLM_MODEL` | 模型名 | `gpt-5.5` |

| 服务 | `LLM_BASE_URL` |
| --- | --- |
| OpenAI | `https://api.openai.com/v1` |
| DeepSeek | `https://api.deepseek.com/v1` |
| 通义千问（阿里云百炼） | `https://dashscope.aliyuncs.com/compatible-mode/v1` |
| Kimi（Moonshot） | `https://api.moonshot.cn/v1` |
| Ollama（本地） | `http://localhost:11434/v1` |

各家的地址和模型名可能会变，以官方文档为准。所用模型必须支持工具调用。

## 工具

| 工具 | 作用 | 需要确认 |
| --- | --- | --- |
| `list_files` | 列出目录内容 | 否 |
| `read_file` | 读取文本文件（上限 100KB） | 否 |
| `search` | 搜索包含某个字符串的行 | 否 |
| `write_file` | 写入完整文件内容 | **是** |
| `remember` | 写入一条长期记忆 | 否 |
| `recall` | 查找长期记忆 | 否 |

## 数据存放位置

agent 的数据都放在工作区的 `.agent/` 目录下：

| 文件 | 内容 |
| --- | --- |
| `.agent/memory.md` | 长期记忆，每行一条。可以直接手动编辑 |
| `.agent/session.json` | 上一次会话的完整历史，供 `-c` 恢复 |

`session.json` 里有 agent 读过的文件内容。用 git 管理时，请把 `.agent/` 加入 `.gitignore`。

## 项目结构

```
├── main.go             # 命令行入口：配置、REPL、写文件确认、会话保存与恢复
├── agent/
│   ├── agent.go        # Agent 循环（核心）
│   ├── tools.go        # 文件工具 + 工作区路径限制
│   ├── memory.go       # 长期记忆
│   ├── session.go      # 会话持久化
│   ├── prompt.go       # 系统提示词
│   └── *_test.go       # 测试（用假服务端模拟模型，不需要 API key）
└── docs/
    ├── AI-Agent-架构与核心模块.md   # agent 架构概念
    └── Go-Agent-实现说明.md         # 本项目的实现细节
```

## 测试

```bash
go test ./...
```

## 文档

- [AI Agent 架构与核心模块](docs/AI-Agent-架构与核心模块.md)：agent 由哪些模块组成。
- [Go Agent 实现说明](docs/Go-Agent-实现说明.md)：代码里每个模块对应架构中的哪一部分，以及为什么这样设计。

## 路线图

已完成：agent 循环、文件工具、多模型支持、长期记忆、会话恢复。

待做，按优先级排列：

1. 上下文管理：历史过长时做截断或摘要
2. 流式输出
3. 按 Ctrl+C 只中断当前任务，不退出程序
4. `edit_file`：局部修改文件
5. `run_command`：执行命令（如 `go test`）
6. 规划工具
7. 可观测性：token 用量、日志
8. 评估（evals）
9. 安全修补：符号链接逃逸、记忆写入确认
