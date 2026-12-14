// 一个最小的命令行 AI agent：在工作区目录里查看、搜索、修改文件。
//
// 使用 OpenAI Chat Completions 格式，通过环境变量切换模型服务：
//
//	LLM_BASE_URL  接口地址，默认 OpenAI（https://api.openai.com/v1）
//	LLM_API_KEY   API key，未设置时使用 OPENAI_API_KEY
//	LLM_MODEL     模型名，默认 gpt-5.5
//
// 用法：
//
//	export LLM_API_KEY=...
//	go run . [-c] [工作区目录，默认当前目录]    -c 继续上次的会话
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"example-agent/agent"
)

func main() {
	resume := flag.Bool("c", false, "继续上次的会话")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "用法: example-agent [-c] [工作区目录，默认当前目录]")
		flag.PrintDefaults()
	}
	flag.Parse()
	root := "."
	if flag.NArg() > 0 {
		root = flag.Arg(0)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	ws := agent.Workspace{Root: root}
	baseURL := getenv("LLM_BASE_URL", "https://api.openai.com/v1")
	model := getenv("LLM_MODEL", "gpt-5.5")
	opts := []option.RequestOption{option.WithBaseURL(baseURL)}
	if key := os.Getenv("LLM_API_KEY"); key != "" {
		opts = append(opts, option.WithAPIKey(key))
	}
	// 长期记忆：保存在工作区的 .agent/memory.md，启动时拼进系统提示词。
	mem := agent.Memory{Path: filepath.Join(root, ".agent", "memory.md")}
	memSection, err := mem.PromptSection()
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取长期记忆失败:", err)
		os.Exit(1)
	}
	tools := append(ws.Tools(), mem.Tools()...)
	a := agent.New(openai.NewClient(opts...), model, agent.SystemPrompt+memSection, tools)

	stdin := bufio.NewReader(os.Stdin)
	readLine := func() (string, bool) {
		line, err := stdin.ReadString('\n')
		if err != nil && line == "" {
			return "", false
		}
		return strings.TrimSpace(line), true
	}

	a.OnToolCall = func(name string, input json.RawMessage) {
		fmt.Printf("  🔧 %s %s\n", name, truncate(string(input), 120))
	}
	a.Confirm = func(name string, input json.RawMessage) bool {
		var in struct{ Path, Content string }
		_ = json.Unmarshal(input, &in)
		fmt.Printf("  ⚠️  agent 想写入 %s（%d 字节）:\n%s\n  允许吗？[y/N] ",
			in.Path, len(in.Content), indent(truncate(in.Content, 800)))
		ans, _ := readLine()
		return strings.EqualFold(ans, "y")
	}

	memInfo := "空"
	if memSection != "" {
		memInfo = "已加载 " + mem.Path
	}
	// 会话持久化：每轮对话后保存到 .agent/session.json，-c 启动时恢复。
	sessionPath := filepath.Join(root, ".agent", "session.json")
	sessionInfo := "新会话（用 -c 启动可继续上次的会话）"
	if *resume {
		n, err := a.LoadSession(sessionPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "恢复会话失败:", err)
			os.Exit(1)
		}
		sessionInfo = fmt.Sprintf("继续上次的会话（%d 条消息）", n)
		if n == 0 {
			sessionInfo = "没有找到上次的会话，开始新会话"
		}
	}

	fmt.Printf("文件助手已启动\n  工作区: %s\n  模型:   %s @ %s\n  记忆:   %s\n  会话:   %s\n输入任务，exit 退出。\n",
		root, model, baseURL, memInfo, sessionInfo)
	if *resume {
		printRecent(a.Transcript(), 6)
	}
	for {
		fmt.Print("\n> ")
		input, ok := readLine()
		if !ok || input == "exit" {
			return
		}
		if input == "" {
			continue
		}
		reply, err := a.Run(context.Background(), input)
		if err != nil {
			fmt.Println("错误:", err)
		} else {
			fmt.Println("\n" + reply)
		}
		// 每轮都保存，Ctrl+C 或崩溃时最多丢失正在进行的这一轮。
		if err := a.SaveSession(sessionPath); err != nil {
			fmt.Println("保存会话失败:", err)
		}
	}
}

// printRecent 回显最近 n 条历史，让用户知道上次聊到哪里。工具结果不显示（通常是大段文件内容）。
func printRecent(entries []agent.Entry, n int) {
	var shown []agent.Entry
	for _, e := range entries {
		if e.Role != "tool" {
			shown = append(shown, e)
		}
	}
	if len(shown) == 0 {
		return
	}
	if len(shown) > n {
		fmt.Printf("\n—— 上次会话的最近 %d 条（共 %d 条，省略更早的）——\n", n, len(shown))
		shown = shown[len(shown)-n:]
	} else {
		fmt.Println("\n—— 上次会话 ——")
	}
	for _, e := range shown {
		text := truncate(strings.ReplaceAll(e.Text, "\n", " "), 200)
		switch {
		case strings.HasPrefix(e.Text, "🔧"):
			fmt.Println("  " + truncate(e.Text, 120))
		case e.Role == "user":
			fmt.Println("> " + text)
		default:
			fmt.Println(text)
		}
	}
	fmt.Println("—— 以上是上次的会话，可以接着聊 ——")
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func indent(s string) string {
	return "    | " + strings.ReplaceAll(s, "\n", "\n    | ")
}
