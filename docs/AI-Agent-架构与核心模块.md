# AI Agent 架构与核心模块

2026-11-28

## 什么是 AI Agent

AI Agent = 大模型 + 工具 + 一个循环：模型自己决定下一步调用什么工具，看到结果后再决定下一步，直到任务完成。关键在于**控制流由模型决定**，而不是由代码写死。

| 形态 | 谁决定下一步 | 典型例子 | 适用场景 |
| --- | --- | --- | --- |
| 单次 LLM 调用 | 无下一步 | 翻译、摘要、分类 | 一问一答即可完成 |
| 工作流 (Workflow) | 你的代码 | 先抽取 → 再校验 → 再入库 | 步骤固定、可提前写清 |
| Agent | 模型 | 修 bug、调研、操作文件系统 | 步骤数和路径事先无法确定 |

判断要不要用 agent，问四个问题：任务是否多步且难以提前写清？结果是否值得更高的成本和延迟？模型是否擅长这类任务？出错能否被发现和回滚？任何一个答案为“否”，就退回到工作流或单次调用。

## 整体架构

![AI Agent 整体架构](architecture.png)

编排层是你写的代码：它把系统提示词、对话历史和工具定义发给模型，模型只负责“决定”，真正操作外部环境的始终是你的工具函数。

## 核心模块详解

一个 agent 由六个模块组成，其中模型、循环、工具三个是必需的，其余三个决定它能走多远。

| 模块 | 职责 | 实现要点 | 必需 |
| --- | --- | --- | --- |
| 模型 (LLM) | 理解任务、推理、选择工具并生成参数 | 如 `claude-opus-5-5`；用 `effort` 控制思考深度 | 是 |
| Agent 循环 | 反复“调用模型 → 执行工具 → 回传结果” | 根据 `stop_reason` 决定继续还是结束；设最大轮数 | 是 |
| 工具系统 | 让模型能读写外部世界（文件、API、数据库、搜索） | 每个工具 = 名称 + 描述 + JSON Schema + 执行函数 | 是 |
| 系统提示词 | 定义角色、目标、边界和工作方式 | 写清“什么算完成”；保持稳定以利用缓存 | 建议 |
| 上下文与记忆 | 短期：本次对话历史；长期：跨会话的知识 | 短期靠 messages 数组，过长时压缩（compaction）或清理旧工具结果；长期靠文件或数据库 | 视任务 |
| 规划 | 把大任务拆成子步骤并跟踪进度 | 现代模型自带推理，多数场景不需单独的规划器；可提供一个 todo 工具让模型记录计划 | 可选 |

工具设计是效果最大的杠杆：描述要说明何时用、何时不用；返回结果要简洁、可读；失败时返回可理解的错误信息，让模型自己纠正。

## Agent 循环的执行流程

整个 agent 的核心就是一个 while 循环：只要模型返回 `stop_reason == "tool_use"`，就执行工具并把结果追加回对话，再调用一次模型。

1. 用户消息进入 `messages` 数组，连同 `system` 和 `tools` 定义一起发给模型。
2. 模型返回的 `content` 里可能有 `text`、`thinking` 和一个或多个 `tool_use` 块（包含 `id`、`name`、`input`）。
3. 把模型返回的**完整** `content` 作为 assistant 消息追加到 `messages`（不要只取文本）。
4. 执行每个 `tool_use`，把所有结果作为 `tool_result` 块（带 `tool_use_id`）放在**同一条** user 消息里追加。失败时设 `is_error: true`，不要丢弃。
5. 回到第 1 步；直到 `stop_reason` 为 `end_turn`（完成）、`max_tokens`（被截断）或 `refusal`（被拒绝）。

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

| stop_reason | 含义 | 循环怎么做 |
| --- | --- | --- |
| `tool_use` | 模型要调用工具 | 执行工具，继续循环 |
| `end_turn` | 模型认为任务完成 | 输出最终回答，退出 |
| `max_tokens` | 输出被截断 | 调大 `max_tokens` 或提示模型继续 |
| `refusal` | 安全分类器拒绝 | 读 `stop_details`，提示用户或走 fallback |
| `pause_turn` | 服务端工具长任务暂停 | 原样发回，让它继续 |

## 工程化模块

Demo 能跑只需上面三个模块；要放到生产环境，还需要下面五块。

| 模块 | 解决什么问题 | 常见做法 |
| --- | --- | --- |
| 错误处理 | 网络抖动、限流、工具异常 | SDK 自带重试（429/5xx）；工具异常转成 `is_error` 结果交给模型；设最大轮数防止死循环 |
| 权限与安全 | 模型误删文件、执行危险命令、提示词注入 | 工具白名单；写操作前人工确认；沙箱执行；把工具返回的内容当数据而非指令 |
| 可观测性 | 出问题时不知道模型做了什么 | 记录每轮的请求、工具调用、耗时和 `usage`；可接 OpenTelemetry |
| 成本与缓存 | 每轮都重发完整历史，token 随轮数增长 | 开启 prompt caching；保持 tools 和 system 不变；按任务调 `effort` |
| 评估 (Eval) | 改了提示词不知道是变好还是变坏 | 准备 20–50 个真实任务及判分标准，每次改动后跑一遍 |

## 实现方式对比

学习原理建议从手写循环开始；做产品时优先考虑少写代码的方式。区别在于两个问题：谁写循环（harness），谁提供运行环境。

| 方式 | 你要写什么 | 循环由谁跑 | 运行环境 | 适合 |
| --- | --- | --- | --- | --- |
| 手写循环（Messages API） | while 循环 + 工具函数 | 你 | 你自己的机器 | 学习原理、需要完全控制 |
| SDK Tool Runner | 只写工具函数（`@beta_tool`） | SDK | 你自己的机器 | 不想写循环但想自己部署 |
| Managed Agents | Agent 配置 + 自定义工具 | Anthropic 服务端 | Anthropic 托管的沙箱容器 | 长任务、需要 bash/文件环境、不想运维 |
| Claude Agent SDK | 一个 prompt + 配置 | SDK（Claude Code 同款） | 你自己的机器 | 想要开箱即用的文件/代码类 agent |

Tool Runner 和 Agent SDK 是两个不同的包：前者是 `anthropic` SDK 里的轻量循环助手，只跑你定义的工具；后者自带读写文件、bash、搜索等内置工具。

## Demo 规划

建议的 demo 是一个命令行“文件助手” agent：用自然语言让它查看、搜索、改写本地文件，约 200 行 Python，每个模块单独一个文件。

```
example-agent/
├── agent/
│   ├── loop.py      # Agent 循环：调用模型、分发工具、判断 stop_reason
│   ├── tools.py     # 工具定义与执行：list_files / read_file / search / write_file
│   ├── prompts.py   # 系统提示词
│   └── memory.py    # 对话历史管理与简单的长期记忆
├── main.py          # 命令行入口（多轮对话 REPL）
└── requirements.txt # anthropic
```

学习路线，每一步都能独立运行：

1. 单次调用：发一句话，打印回复，熟悉 `messages` 和 `content` 结构。
2. 单个工具：加一个 `list_files`，观察 `tool_use` / `tool_result` 如何往返。
3. 完整循环：加入 while 循环和多个工具，让模型自己组合调用。
4. 安全：`write_file` 执行前要求用户确认；限制只能访问工作目录。
5. 多轮与记忆：保留对话历史，并把关键事实写入本地文件。
6. 对比：用 Tool Runner 重写一版，体会哪些代码被 SDK 接管了。

待定：运行需要 Anthropic API 凭证（`ANTHROPIC_API_KEY` 或 `ant auth login`）；本机是 Python 3.9，可能需要升级到 3.10+。
