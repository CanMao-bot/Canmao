package adapter

import (
	"strings"
	"testing"
)

func TestDescribeTransportReportsBotgoAndSandbox(t *testing.T) {
	bot, _ := newTestBot(t)
	info := bot.DescribeTransport()
	if !strings.Contains(info.Kind, "botgo") {
		t.Fatalf("接入方式未声明 botgo: %q", info.Kind)
	}
	if info.Sandbox {
		t.Fatal("正式环境被标成沙箱")
	}

	sandbox, err := New(Config{AppID: "APPID", Secret: "SECRET", Sandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	if info := sandbox.DescribeTransport(); !info.Sandbox {
		t.Fatal("沙箱配置未反映到运行时自述")
	}
}