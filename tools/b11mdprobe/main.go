// b11mdprobe 只做一件事: 在真实 QQ markdown 通道(msg_type=2)下发一条
// 包含表格/围栏代码块/删除线/有序列表的探测消息, 由人看端上结果。
//
// 安全约束:
//   - 没有 -confirm 时退出码 2, 且在创建/发起任何请求之前返回;
//   - 不判断这四种语法是否渲染, 只打印 HTTP 状态与响应, 避免把推断当结论。
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// probeMarkdown 只包含要探测的四种语法。这里不断言任何渲染结果。
var probeMarkdown = strings.Join([]string{
	"# B11 markdown 边界探测",
	"",
	"## 表格",
	"",
	"| 列 A | 列 B |",
	"| --- | --- |",
	"| 单元格 1 | 单元格 2 |",
	"",
	"## 围栏代码块",
	"",
	"```go",
	`fmt.Println("b11")`,
	"```",
	"",
	"## 删除线",
	"",
	"~~这一行应该显示删除线~~",
	"",
	"## 有序列表",
	"",
	"1. 第一项",
	"2. 第二项",
	"3. 第三项",
}, "\n")

type probePayload struct {
	MsgType  int `json:"msg_type"`
	Markdown struct {
		Content string `json:"content"`
	} `json:"markdown"`
	MsgID  string `json:"msg_id,omitempty"`
	MsgSeq int    `json:"msg_seq,omitempty"`
}

func usage(stderr io.Writer) {
	fmt.Fprintln(stderr, "用法: b11mdprobe -confirm -url <消息接口URL> -token <access_token> [-msg-id <被动回复消息ID>] [-msg-seq N]")
	fmt.Fprintln(stderr, "说明: 不带 -confirm 时退出码 2, 不发起任何网络请求。")
}

// run 是可测试入口。client 为 nil 时才使用 http.DefaultClient, 且只在
// -confirm 通过之后才赋值——保证缺开关的路径连客户端都不会创建。
func run(args []string, getenv func(string) string, client *http.Client, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("b11mdprobe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	confirm := fs.Bool("confirm", false, "显式确认: 允许发送一条真实探测消息")
	url := fs.String("url", "", "消息接口完整 URL, 例如 https://api.sgroup.qq.com/v2/groups/<gid>/messages")
	token := fs.String("token", "", "access_token; 也可用环境变量 QQ_BOT_TOKEN")
	msgID := fs.String("msg-id", "", "可选: 被动回复的 msg_id")
	msgSeq := fs.Int("msg-seq", 0, "可选: 与 msg_id 配套的 msg_seq, 默认 1")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			usage(stderr)
			return 0
		}
		return 2
	}
	if !*confirm {
		fmt.Fprintln(stderr, "拒绝执行: 缺少 -confirm。本次未发起任何网络请求。")
		usage(stderr)
		return 2
	}
	if *token == "" && getenv != nil {
		*token = getenv("QQ_BOT_TOKEN")
	}
	*url = strings.TrimSpace(*url)
	*token = strings.TrimSpace(*token)
	if *url == "" || *token == "" {
		fmt.Fprintln(stderr, "拒绝执行: -confirm 需要同时提供 -url 与 -token(或 QQ_BOT_TOKEN)。本次未发起任何网络请求。")
		return 2
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	payload := probePayload{MsgType: 2, MsgID: *msgID}
	payload.Markdown.Content = probeMarkdown
	if payload.MsgID != "" {
		payload.MsgSeq = *msgSeq
		if payload.MsgSeq <= 0 {
			payload.MsgSeq = 1
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(stderr, "编码请求失败: %v\n", err)
		return 1
	}
	req, err := http.NewRequest(http.MethodPost, *url, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(stderr, "构造请求失败: %v\n", err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "QQBot "+*token)

	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "请求失败: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	fmt.Fprintf(stdout, "POST %s\nHTTP %d\n响应: %s\n", *url, resp.StatusCode, strings.TrimSpace(string(respBody)))
	fmt.Fprintln(stdout, "提醒: 本脚本只发送探测消息, 不判断表格/围栏代码块/删除线/有序列表是否渲染; 请人工看端上结果。")
	if resp.StatusCode/100 != 2 {
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, nil, os.Stdout, os.Stderr))
}
