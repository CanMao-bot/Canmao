package ai

import (
	"log"
	"path"
	"strings"
	"sync"
	"time"

	"gobot/core"
)

// B22 ①：敏感路径默认拒绝。
//
// 真机事故 A 的入口不是"模型想偷密钥"，而是"模型为了回答问题顺手读了一下配置文件"：
// run=87 的输入是「你的子代理上可以用的 deepseek 模型有哪些？」，它就把
// config.yaml 读进了上下文。同一轮 workspace_read 因为"禁止越出当前工作区"被拒，
// 但 read_file 是主人专属的全盘工具，直接绕过了工作区边界。
//
// 边界因此要按"文件本身"划，而不是按"工具是谁的"划：命中敏感文件名的读取一律拒绝，
// 任何人（含主人）都不能用"以后都允许"永久放行——那种永久授权正好是这次事故的形状。
// 确需读取只能由主人发 /readsecret 发一张一次性许可（60 秒、单次、按文件名匹配）。

// secretPermitTTL 是一次性读取许可的有效期。
const secretPermitTTL = 60 * time.Second

// sensitiveFileReason 返回该路径属于哪类敏感文件；空串表示不敏感。
// 只看基名（大小写不敏感）：config.yaml 放在哪个目录都是配置，权限不该随目录变。
func sensitiveFileReason(filePath string) string {
	// 统一分隔符：Windows 用 \，而 path.Base 只认 /。
	normalized := strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/")
	base := strings.ToLower(strings.Trim(path.Base(normalized), `"'`))
	if base == "" || base == "." || base == "/" {
		return ""
	}
	switch {
	case base == "config.yaml" || base == "config.yml":
		return "程序配置文件"
	case base == ".env" || strings.HasPrefix(base, ".env."):
		return "环境变量文件"
	case strings.HasPrefix(base, "credentials"):
		return "凭据文件"
	case strings.HasSuffix(base, ".pem"):
		return "证书/私钥文件"
	case base == "id_rsa" || strings.HasPrefix(base, "id_rsa"):
		return "SSH 私钥"
	case strings.HasSuffix(base, ".key"):
		return "密钥文件"
	case strings.Contains(base, "appsettings") && strings.Contains(base, "secret"):
		return "含密钥的配置"
	}
	return ""
}

// sensitiveToolTarget 返回某次工具调用触碰的敏感文件与类别。
//
// read_file / workspace_read 直接看 path 参数；run_command 没有结构化路径，
// 只能从命令文本里认"读这些文件的命令"（Get-Content / cat / Select-String /
// findstr / grep 等，以及所有把这几个文件名当参数的写法）。
func sensitiveToolTarget(name string, args map[string]interface{}) (string, string) {
	switch name {
	case "read_file", "workspace_read":
		target := strArg(args, "path")
		return target, sensitiveFileReason(target)
	case "run_command":
		command := strArg(args, "command")
		return sensitiveCommandTarget(command)
	}
	return "", ""
}

// sensitiveCommandTarget 在命令文本里找敏感文件名。
//
// 这里刻意不做"先认动词再认路径"的两段判定：只要命令里出现敏感文件名就拒绝。
// 理由是可绕过面太大（Get-Content、gc、type、Get-Item … .Value、Import-Csv、
// certutil、base64、复制到别处再读），而白名单式动词识别漏一个就等于没拦。
// 误伤代价只是"这条命令被拒并说明原因"，用户可以让主人发一次性许可。
func sensitiveCommandTarget(command string) (string, string) {
	for _, token := range commandTokens(command) {
		if reason := sensitiveFileReason(token); reason != "" {
			return token, reason
		}
	}
	return "", ""
}

// commandTokens 把命令拆成候选路径片段。
// 只处理分隔符与常见参数前缀，不做完整 shell 解析——目标是"认出文件名字面量"。
func commandTokens(command string) []string {
	fields := strings.FieldsFunc(command, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', ';', '|', ',', '(', ')', '{', '}', '=', '\'', '"', '`':
			return true
		}
		return false
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(strings.TrimLeft(f, "-/"))
		// -Path=.\config.yaml / --file=config.yaml 这类参数：丢掉前缀再试一次。
		if i := strings.IndexByte(f, ':'); i > 0 && i < len(f)-1 {
			out = append(out, f[:i], f[i+1:])
			continue
		}
		out = append(out, f)
	}
	return out
}

// secretPermits 保存主人发放的一次性读取许可。
//
// 刻意不是 allow.Store 那种"永久授权"：map 里只有到期时间，consume 即删除。
// 也没有"授予发起人"的概念——许可属于这台机器上的一次动作，不属于某个用户。
type secretPermits struct {
	mu    sync.Mutex
	until map[string]time.Time // 归一化文件名 -> 到期时间
}

func newSecretPermits() *secretPermits {
	return &secretPermits{until: map[string]time.Time{}}
}

// permitKey 用文件名作键：/readsecret 收到的是人写的路径，工具里出现的可能是
// 相对路径（.\config.yaml）或绝对路径，这里不解析 cwd，只比对文件名。
func permitKey(target string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(target), "\\", "/")
	return strings.ToLower(path.Base(normalized))
}

func (p *secretPermits) grant(target string, ttl time.Duration) {
	key := permitKey(target)
	if key == "" || key == "." || key == "/" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.until[key] = time.Now().Add(ttl)
}

// consume 命中即作废：同一张许可不能读第二次。
func (p *secretPermits) consume(target string) bool {
	key := permitKey(target)
	if key == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	expireAt, ok := p.until[key]
	if !ok {
		return false
	}
	delete(p.until, key)
	return time.Now().Before(expireAt)
}

// sensitivePathDecision 是执行器里的硬闸门。返回 false 时调用方必须直接拒绝，
// 不进入审批、不执行回调——审批体系可以被"以后都允许"永久放行，这里不行。
func (s *Service) sensitivePathDecision(t Tool, args map[string]interface{}) (bool, string) {
	target, reason := sensitiveToolTarget(t.Function.Name, args)
	if reason == "" {
		return true, ""
	}
	if s.secretPermits != nil && s.secretPermits.consume(target) {
		log.Printf("[ai] sensitive_path decision=permit_once tool=%s file=%s kind=%q",
			t.Function.Name, permitKey(target), reason)
		return true, ""
	}
	log.Printf("[ai] sensitive_path decision=denied tool=%s file=%s kind=%q",
		t.Function.Name, permitKey(target), reason)
	return false, "已拒绝：`" + target + "` 属于" + reason + "，默认不读取。\n" +
		"读取它会把这些内容带进模型上下文并写入执行记录；确需读取时，请主人发送 `/readsecret " + target +
		"` 发放一次性许可（60 秒内有效、仅一次，且内容仍会被强制脱敏）。\n" +
		"不要改用其它命令或工具绕过这条限制。"
}

// handleReadSecret 处理主人的一次性读取许可（命令入口见 commands.go）。
// 它只接受人类输入的命令：命令解析发生在模型调用之前，模型无法给自己发许可。
func (s *Service) handleReadSecret(bot *core.Bot, ev *core.Event, arg string) bool {
	target := strings.TrimSpace(strings.Trim(arg, `"'`))
	if target == "" {
		bot.Reply(ev, "用法: /readsecret <文件路径>\n发放一次性读取许可：60 秒内有效、仅一次；读取内容仍会被强制脱敏。")
		return true
	}
	if reason := sensitiveFileReason(target); reason == "" {
		bot.Reply(ev, target+" 不在敏感文件清单里，直接读取即可，不需要许可。")
		return true
	}
	if s.secretPermits == nil {
		bot.Reply(ev, "一次性许可不可用（服务未初始化）。")
		return true
	}
	s.secretPermits.grant(target, secretPermitTTL)
	bot.Reply(ev, "已发放一次性读取许可: "+permitKey(target)+"\n60 秒内有效、仅一次；内容进上下文和落库前仍会被强制脱敏。")
	return true
}
