package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gobot/services/ai"
)

// SetImageHandler persists captures through the existing conversation file store.
func (s *Service) SetImageHandler(handler func(context.Context, string, []byte, bool) (string, error)) {
	s.imageHandler = handler
}

func (s *Service) NewBrowserTool(scriptPath string) ai.Tool {
	t := ai.NewTool("browser", "浏览网页、执行页面JS或截取网页。action=open读取渲染文本，screenshot截图（默认保存并发到当前聊天），exec执行extra中的JS。steps可在同一页面依次click/fill/press/wait/scroll后再读取或截图；每次调用打开新页面。只支持http/https。截图文件自动保存到本会话目录，不要传服务器输出路径。",
		map[string]*ai.ToolParam{
			"action":    {Type: "string", Enum: []string{"open", "screenshot", "exec"}},
			"url":       {Type: "string", Description: "网页HTTP/HTTPS地址"},
			"extra":     {Type: "string", Description: "exec时必填JS；截图时可选文件名（不接受路径）"},
			"send":      {Type: "boolean", Description: "截图是否发送到当前聊天，默认true；false只保存"},
			"full_page": {Type: "boolean", Description: "是否截完整网页，默认true"},
			"wait_ms":   {Type: "integer", Description: "页面加载后等待毫秒，默认1500，最多10000"},
			"steps": {Type: "array", Description: "可选，在同一页面依次执行的操作，最多20步", Items: map[string]interface{}{
				"type": "object", "required": []string{"action"}, "additionalProperties": false,
				"properties": map[string]interface{}{
					"action":   map[string]interface{}{"type": "string", "enum": []string{"click", "fill", "press", "wait", "scroll"}},
					"selector": map[string]interface{}{"type": "string"},
					"value":    map[string]interface{}{"type": "string"},
				},
			}},
		}, []string{"action", "url"}, func(ctx context.Context, args map[string]interface{}) (string, error) {
			action, _ := args["action"].(string)
			if action != "open" && action != "screenshot" && action != "exec" {
				return "", fmt.Errorf("不支持的浏览器操作")
			}
			rawURL, _ := args["url"].(string)
			u, err := url.Parse(rawURL)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return "", fmt.Errorf("网页地址必须为http/https URL")
			}
			extra, _ := args["extra"].(string)
			if action == "exec" && strings.TrimSpace(extra) == "" {
				return "", fmt.Errorf("exec需要extra提供JS")
			}
			if steps, ok := args["steps"].([]interface{}); ok && len(steps) > 20 {
				return "", fmt.Errorf("浏览器操作最多20步")
			}
			options := map[string]interface{}{}
			for k, v := range args {
				options[k] = v
			}
			options["proxy"] = s.cfg.Proxy
			if action == "screenshot" {
				return s.capture(ctx, scriptPath, options, extra, "web")
			}
			return s.runScript(ctx, scriptPath, options)
		})
	t.Risk = ai.RiskLow // JS and interaction receive a hard floor per call.
	return t
}

func (s *Service) NewDesktopScreenshotTool(scriptPath string) ai.Tool {
	t := ai.NewTool("desktop_screenshot", "截取运行机器当前桌面，保存到当前会话文件目录，默认发送截图到当前聊天。monitor=0截所有屏幕，1起为具体屏幕；须主人/管理员审批或授权。无图形桌面或未登录的服务会话可能不支持。",
		map[string]*ai.ToolParam{
			"monitor": {Type: "integer", Description: "0=所有屏幕（默认），1起选择屏幕"},
			"send":    {Type: "boolean", Description: "是否发送到当前聊天，默认true；false只保存"},
		}, nil, func(ctx context.Context, args map[string]interface{}) (string, error) {
			return s.capture(ctx, scriptPath, args, "", "desktop")
		})
	t.Risk = ai.RiskHigh
	return t
}

func (s *Service) capture(ctx context.Context, scriptPath string, args map[string]interface{}, name, prefix string) (string, error) {
	if s.imageHandler == nil {
		return "", fmt.Errorf("截图文件保存服务未配置")
	}
	if strings.ContainsAny(name, `/\:`) || name == "." || name == ".." {
		return "", fmt.Errorf("截图仅接受文件名，不接受目录路径")
	}
	dir, err := os.MkdirTemp("", "canmao-capture-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	output := filepath.Join(dir, "capture.png")
	options := map[string]interface{}{}
	for k, v := range args {
		options[k] = v
	}
	options["output"] = output // Only our temporary path is passed to the capture process.
	if _, err := s.runScript(ctx, scriptPath, options); err != nil {
		return "", err
	}
	f, err := os.Open(output)
	if err != nil {
		return "", fmt.Errorf("截图未生成: %w", err)
	}
	defer f.Close()
	const maxBytes = 20 * 1024 * 1024
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxBytes {
		return "", fmt.Errorf("截图超过20MiB，请缩小截图范围")
	}
	if !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return "", fmt.Errorf("截图返回的不是PNG图片")
	}
	if name == "" {
		name = fmt.Sprintf("%s_%d.png", prefix, time.Now().UnixNano())
	}
	if !strings.HasSuffix(strings.ToLower(name), ".png") {
		name += ".png"
	}
	send := true
	if v, ok := args["send"].(bool); ok {
		send = v
	}
	return s.imageHandler(ctx, name, data, send)
}

// probePython verifies that a LookPath hit actually runs. Windows ships
// "python3.exe"/"python.exe" app execution alias stubs in WindowsApps that
// LookPath finds happily but that exit with 9009 ("Python was not found") for
// every argument, so LookPath alone is not proof of a usable interpreter.
func probePython(program string, prefix []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := append(append([]string{}, prefix...), "-c", "print(1)")
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.WaitDelay = time.Second
	configureProcess(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return fmt.Errorf("探测超时: %w", ctx.Err())
	}
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return fmt.Errorf("%w（%s）", err, detail)
		}
		return err
	}
	if got := strings.TrimSpace(stdout.String()); got != "1" {
		return fmt.Errorf("探测输出异常: %q", got)
	}
	return nil
}

func (s *Service) pythonCommand() (string, []string, error) {
	if s.cfg.Python != "" {
		return s.cfg.Python, nil, nil
	}
	candidates := []struct {
		name string
		args []string
	}{
		{"python3", nil},
		{"python", nil},
		{"py", []string{"-3"}}, // The py launcher needs -3 to pick a Python 3 install.
	}
	var rejected []string
	for _, candidate := range candidates {
		path, err := exec.LookPath(candidate.name)
		if err != nil {
			continue
		}
		if err := probePython(path, candidate.args); err != nil {
			rejected = append(rejected, fmt.Sprintf("%s: %v", path, err))
			continue
		}
		return path, candidate.args, nil
	}
	message := "未找到可用的Python，请安装Python或配置web.python"
	if len(rejected) > 0 {
		message += "；以下候选能被找到但无法执行：" + strings.Join(rejected, "；")
	}
	message += "。若在 Windows 上看到退出码 9009 或“Python was not found”，可能是 Windows 应用执行别名桩，可在 设置→应用→高级应用设置→应用执行别名 关闭它"
	return "", nil, fmt.Errorf("%s", message)
}

func (s *Service) runScript(ctx context.Context, scriptPath string, options map[string]interface{}) (string, error) {
	program, prefix, err := s.pythonCommand()
	if err != nil {
		return "", err
	}
	input, err := json.Marshal(options)
	if err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, program, append(prefix, scriptPath, "--json")...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8", "PYTHONUTF8=1")
	configureProcess(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	if cctx.Err() != nil {
		return "", fmt.Errorf("截图/浏览器执行中断: %w", cctx.Err())
	}
	var response struct {
		OK    bool   `json:"ok"`
		Text  string `json:"text"`
		Error string `json:"error"`
	}
	if decodeErr := json.Unmarshal(stdout.Bytes(), &response); decodeErr != nil {
		if err != nil {
			return "", fmt.Errorf("Python执行失败: %w; %s", err, strings.TrimSpace(stderr.String()))
		}
		return "", fmt.Errorf("截图/浏览器返回无效JSON: %w", decodeErr)
	}
	if !response.OK {
		return "", fmt.Errorf("截图/浏览器失败: %s", response.Error)
	}
	if err != nil {
		return "", fmt.Errorf("Python执行失败: %w", err)
	}
	return response.Text, nil
}
