//go:build ignore

// echo 插件示例。它是一个 .so 插件源码而不是独立程序:
// 插件必须以 package main 编译(-buildmode=plugin), 通过导出符号 Plugin 被主程序加载,
// 因此本文件没有也不需要 func main()。用 ignore 构建标签把示例排除在
// `go build ./...` / `go vet ./...` 的常规构建之外, 需要时显式编译:
//
//	go build -buildmode=plugin -o echo.so ./examples/echo/main.go
package main

import (
	"context"
	"fmt"
	"strings"

	"gobot/pluginapi"
)

type echoPlugin struct {
	pluginapi.Base
	sender pluginapi.Sender
}

var Plugin = func() pluginapi.Plugin {
	return &echoPlugin{}
}

func (e *echoPlugin) Name() string { return "echo" }

func (e *echoPlugin) Init(s pluginapi.Sender) error {
	e.sender = s
	return nil
}

func (e *echoPlugin) OnEvent(ctx context.Context, ev *pluginapi.Event) (string, bool) {
	t := strings.TrimSpace(ev.Message)
	if strings.HasPrefix(t, "/echo ") {
		return strings.TrimSpace(strings.TrimPrefix(t, "/echo ")), true
	}
	return "", false
}

func (e *echoPlugin) Tools() []pluginapi.Tool {
	return []pluginapi.Tool{
		{
			Name:        "calc_add",
			Description: "计算两个数字的和",
			Risk:        1, // 低风险
			Parameters: map[string]*pluginapi.Param{
				"a": {Type: "number", Description: "第一个数字", Required: true},
				"b": {Type: "number", Description: "第二个数字", Required: true},
			},
			Call: func(ctx context.Context, args map[string]interface{}) (string, error) {
				a := args["a"].(float64)
				b := args["b"].(float64)
				return fmt.Sprintf("%.0f + %.0f = %.0f", a, b, a+b), nil
			},
		},
	}
}
