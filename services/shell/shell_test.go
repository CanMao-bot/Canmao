package shell

import (
	"context"
	"errors"
	"gobot/core"
	"gobot/services/ai"
	"gobot/store/workspace"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRunShell(t *testing.T) {
	out, err := runShell(context.Background(), "echo hello; whoami", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "hello") {
		t.Fatal("输出为空")
	}
}

func TestShellDefaultsToCurrentGroupWorkspace(t *testing.T) {
	st, err := workspace.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tool := NewShellToolWithWorkspace(st)
	ctx := core.WithEvent(context.Background(), &core.Event{UserID: "3", GroupID: "10", DetailType: "group"})
	dir, err := st.Directory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	command := "pwd"
	if runtime.GOOS == "windows" {
		command = "(Get-Location).Path"
	}
	result, err := tool.Callback(ctx, map[string]interface{}{"command": command})
	if err != nil || filepath.Clean(result) != dir {
		t.Fatal(result, err)
	}
}

func TestRunShellTimeout(t *testing.T) {
	command := "sleep 5"
	if runtime.GOOS == "windows" {
		command = "Start-Sleep -Seconds 5"
	}
	_, err := runShell(context.Background(), command, "", 1)
	if err == nil {
		t.Fatal("应超时报错")
	}
}

func TestCommandLimitsRelaxOnlyInCodeMode(t *testing.T) {
	workTimeout, workLimit := commandLimits(context.Background())
	if workTimeout != 30 || workLimit != 8000 {
		t.Fatalf("work 模式限制 = (%d,%d), want (30,8000)", workTimeout, workLimit)
	}
	codeCtx := ai.WithSessionMode(context.Background(), ai.ModeCode)
	codeTimeout, codeLimit := commandLimits(codeCtx)
	if codeTimeout != 120 || codeLimit != 20000 {
		t.Fatalf("code 模式限制 = (%d,%d), want (120,20000)", codeTimeout, codeLimit)
	}
	// 模式只放宽读取额度，不改变工具风险等级。
	if riskFor := NewShellTool().Risk; riskFor != ai.RiskHigh {
		t.Fatalf("run_command 风险必须保持 RiskHigh, got %v", riskFor)
	}
}

func TestRunShellDirectoryUnicodeAndCancellation(t *testing.T) {
	dir := t.TempDir()
	command := "pwd; echo 中文输出"
	if runtime.GOOS == "windows" {
		command = "(Get-Location).Path; Write-Output '中文输出'"
	}
	out, err := runShell(context.Background(), command, dir, 10)
	if err != nil || !strings.Contains(out, dir) || !strings.Contains(out, "中文输出") {
		t.Fatalf("%s: %v", out, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := runShell(ctx, command, dir, 10); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
