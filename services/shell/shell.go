package shell

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gobot/services/ai"
	"gobot/store/workspace"
)

// NewShellTool 创建系统命令执行工具
func NewShellTool() ai.Tool {
	return NewShellToolWithWorkspace(nil)
}

func NewShellToolWithWorkspace(workspaces *workspace.Store) ai.Tool {
	return NewShellToolWithWorkspaceAndTimeout(workspaces, 0)
}

// NewShellToolWithWorkspaceAndTimeout 在装配处注入工具级硬超时。
//
// B22 之前 run_command 没有工具级超时：执行器只在 Tool.Timeout<=0 时兜底 2 分钟，
// 真机出现过 elapsed_ms=67914 的挂起记录。超时值走 ai.tool_timeout（默认 120s），
// 由 main 在注册工具时传入，避免把配置硬编码进这个包。
func NewShellToolWithWorkspaceAndTimeout(workspaces *workspace.Store, toolTimeout time.Duration) ai.Tool {
	t := ai.NewTool("run_command", "在运行机器上执行系统命令并返回输出。支持工作目录与超时。真实主人发起时免审核；其他用户按配置进行 AI 审核或人工审批。",
		map[string]*ai.ToolParam{
			"command": {Type: "string", Description: "要执行的 shell 命令"},
			"workdir": {Type: "string", Description: "工作目录(可选)"},
			"timeout": {Type: "integer", Description: "超时秒数(可选, 默认30)"},
		},
		[]string{"command"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			cmdStr, _ := args["command"].(string)
			if strings.TrimSpace(cmdStr) == "" {
				return "错误: command 不能为空", nil
			}
			workdir, _ := args["workdir"].(string)
			if workspaces != nil && (workdir == "" || !filepath.IsAbs(workdir)) {
				// 子代理的 WorkDir 已在 AI 层校验过“在允许根内”，这里只当默认目录用。
				base := ai.WorkDirFromContext(ctx)
				if base == "" {
					dir, err := workspaces.Directory(ctx)
					if err != nil {
						return "", err
					}
					base = dir
				}
				workdir = filepath.Join(base, workdir)
			}
			timeout, _ := commandLimits(ctx)
			if t, ok := args["timeout"].(float64); ok && t > 0 {
				timeout = int(t)
			}
			out, err := runShell(ctx, cmdStr, workdir, timeout)
			if err != nil {
				return out, err
			}
			return out, nil
		})
	// Keep the hard risk floor; the executor selects configured AI or manual review.
	t.Risk = ai.RiskHigh
	if toolTimeout > 0 {
		t.Timeout = toolTimeout
	}
	if runtime.GOOS == "windows" {
		t.Function.Description += " 当前机器是 Windows，实际使用 PowerShell。必须使用 PowerShell 语法（Get-ChildItem、Select-Object、Get-Random、$null），不要使用 /dev/null、head、shuf、bash heredoc、cmd 的 %变量% 或 & 连接符。调用 .NET 文件API时使用绝对路径或(Join-Path (Get-Location) '文件')，cd不会同步.NET当前目录。"
	} else {
		t.Function.Description += " 当前机器使用 bash（不可用时使用 sh），请使用对应的 Shell 语法。"
	}
	if workspaces != nil {
		t.Function.Description += " 省略workdir时在当前群/私聊工作区执行，相对目录以该工作区为基准；系统命令本身仍具有完整主机权限。"
	}
	return t
}

// commandLimits 返回默认超时与输出上限。代码模式放宽读取构建/测试日志的额度，
// 但不改变风险等级、审批、store/allow 或 command_review。
func commandLimits(ctx context.Context) (timeoutSeconds, outputLimit int) {
	if ai.ModeFromContext(ctx) == ai.ModeCode {
		return 120, 20000
	}
	return 30, 8000
}

func runShell(ctx context.Context, cmdStr, workdir string, timeout int) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	program, args := shellCommand(cmdStr)
	cmd := exec.CommandContext(cctx, program, args...)
	configureProcess(cmd)
	// Some shell children inherit the output pipes after cancellation.
	cmd.WaitDelay = time.Second
	if workdir != "" {
		cmd.Dir = workdir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// 截断输出, 避免 token 爆炸；代码模式放宽到 20000 字符以容纳构建/测试日志。
	_, maxLen := commandLimits(ctx)
	err := cmd.Run()
	out := stdout.String() + stderr.String()
	if len([]rune(out)) > maxLen {
		out = string([]rune(out)[:maxLen]) + "\n...(输出过长已截断)"
	}
	if cctx.Err() == context.DeadlineExceeded {
		// 包上 DeadlineExceeded，让执行器的 toolFailureReason 归到 timeout，
		// 而不是兜底成 error（B22：真机 34 次失败全落 error，分不清超时和内部异常）。
		return out, fmt.Errorf("命令执行超时(%d秒): %w", timeout, context.DeadlineExceeded)
	}
	if cctx.Err() != nil {
		return strings.TrimSpace(out), cctx.Err()
	}
	if err != nil {
		return strings.TrimSpace(out), err
	}
	return strings.TrimSpace(out), nil
}

func shellCommand(command string) (string, []string) {
	if runtime.GOOS == "windows" {
		program := "powershell.exe"
		if path, err := exec.LookPath("pwsh.exe"); err == nil {
			program = path
		}
		// Keep Chinese output readable regardless of the host code page.
		command = "[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false); $OutputEncoding = [Console]::OutputEncoding; " + command
		return program, []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", command}
	}
	if path, err := exec.LookPath("bash"); err == nil {
		return path, []string{"-c", command}
	}
	return "/bin/sh", []string{"-c", command}
}
