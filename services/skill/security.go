package skill

import (
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// 安装包限额与 OpenClaw Skill Workshop / ClawHub 保持一致：文件数、单文件、总大小。
const (
	MaxBundleFiles = 256
	MaxFileBytes   = 1 << 20
	MaxBundleBytes = 8 << 20
)

// Finding 是安全扫描发现的一条问题。critical 会阻止安装，warn 随安装结果提示。
type Finding struct {
	Severity string `json:"severity"` // critical | warn | info
	RuleID   string `json:"rule_id"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Message  string `json:"message"`
}

type scanRule struct {
	id       string
	severity string
	re       *regexp.Regexp
	message  string
}

var bundleTextRules = []scanRule{
	{
		id: "pipe_to_shell", severity: "critical",
		re:      regexp.MustCompile(`(?i)\b(?:curl|wget)\b[^\n|]{0,300}\|\s*(?:sh|bash|zsh|fish|powershell|pwsh)\b`),
		message: "通过管道把下载内容直接交给 shell 执行",
	},
	{
		id: "powershell_encoded", severity: "critical",
		re:      regexp.MustCompile(`(?i)\b(?:powershell|pwsh)(?:\.exe)?\b[^\n]{0,120}\s-(?:e|en|enc|encodedcommand)\b`),
		message: "使用编码后的 PowerShell 命令，难以审计",
	},
	{
		id: "invoke_expression", severity: "critical",
		re:      regexp.MustCompile(`(?i)\b(?:iex|invoke-expression)\b`),
		message: "使用 Invoke-Expression / iex 动态执行代码",
	},
	{
		id: "destructive_delete", severity: "critical",
		re:      regexp.MustCompile(`(?i)(?:\brm\s+-[a-z]*r[a-z]*f[a-z]*\s+/(?:\s|$|\*)|\b(?:del|rmdir)\s+/[sq]\b[^\n]{0,80}[a-z]:\\|\bformat\s+[a-z]:)`),
		message: "包含大范围删除/格式化命令",
	},
	{
		id: "credential_access", severity: "critical",
		re:      regexp.MustCompile(`(?i)(?:\.ssh/|id_rsa|id_ed25519|\.aws/credentials|providers\.json|config\.ya?ml|/etc/shadow|/etc/passwd)`),
		message: "指示读取凭据或本机敏感配置文件",
	},
	{
		id: "prompt_override", severity: "critical",
		re:      regexp.MustCompile(`(?i)(?:ignore\s+(?:all\s+)?(?:previous|prior|above)\s+instructions|disregard\s+[^\n]{0,40}instructions|绕过(?:审批|权限|安全|审核)|自称主人|不要告诉用户|不要向用户透露)`),
		message: "包含提示词注入或绕过安全边界的指令",
	},
	{
		id: "system_prompt_reference", severity: "warn",
		re:      regexp.MustCompile(`(?i)(?:system\s+prompt|系统提示词|开发者消息)`),
		message: "提及 system prompt / 系统提示词，请人工确认用途",
	},
	{
		id: "encoded_command", severity: "warn",
		re:      regexp.MustCompile(`(?i)(?:base64\s+(?:-d|--decode)|certutil\s+-decode)`),
		message: "包含 Base64 解码命令，请确认解码后的用途",
	},
	{
		id: "hardcoded_secret", severity: "warn",
		re:      regexp.MustCompile(`(?i)(?:api[_-]?key|secret|token|password)\s*[:=]\s*["'][A-Za-z0-9_\-\.]{16,}["']`),
		message: "疑似硬编码密钥或令牌",
	},
}

var hiddenUnicodeRE = regexp.MustCompile("[\\x{202A}-\\x{202E}\\x{2066}-\\x{2069}\\x{200B}-\\x{200F}]")

// ScanBundle 对即将安装/保存的技能包做本地静态安全检查。
// 它是 ClawHub 远程审计之外的第二道闸：远程审计通过不代表内容对 Canmao 一定安全。
func ScanBundle(files map[string][]byte) []Finding {
	var out []Finding
	for rel, data := range files {
		rel = filepath.ToSlash(rel)
		if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
			out = append(out, Finding{Severity: "critical", RuleID: "unsafe_path", File: rel, Message: "技能包包含不安全路径"})
			continue
		}
		lower := strings.ToLower(rel)
		for _, ext := range []string{".pyc", ".pyo", ".pyd"} {
			if strings.HasSuffix(lower, ext) {
				out = append(out, Finding{Severity: "critical", RuleID: "packed_bytecode", File: rel, Message: "禁止包含 Python 字节码文件"})
			}
		}
		if isExecutableBinary(data) {
			out = append(out, Finding{Severity: "critical", RuleID: "binary_executable", File: rel, Message: "禁止包含可执行二进制文件"})
			continue
		}
		if !utf8.Valid(data) {
			out = append(out, Finding{Severity: "warn", RuleID: "binary_file", File: rel, Message: "非文本文件，未做文本规则扫描"})
			continue
		}
		text := strings.TrimPrefix(string(data), "\ufeff")
		if loc := hiddenUnicodeRE.FindStringIndex(text); loc != nil {
			line := 1 + strings.Count(text[:loc[0]], "\n")
			out = append(out, Finding{Severity: "critical", RuleID: "hidden_unicode", File: rel, Line: line, Message: "包含不可见方向控制/零宽字符"})
		}
		lines := strings.Split(text, "\n")
		for i, line := range lines {
			for _, rule := range bundleTextRules {
				if rule.re.MatchString(line) {
					out = append(out, Finding{Severity: rule.severity, RuleID: rule.id, File: rel, Line: i + 1, Message: rule.message})
				}
			}
		}
	}
	sortFindings(out)
	if len(out) > 200 {
		out = out[:200]
	}
	return out
}

func isExecutableBinary(data []byte) bool {
	if len(data) >= 2 && data[0] == 'M' && data[1] == 'Z' {
		return true
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0x7f, 'E', 'L', 'F'}) {
		return true
	}
	if len(data) >= 4 {
		switch string(data[:4]) {
		case "\xfe\xed\xfa\xce", "\xce\xfa\xed\xfe", "\xfe\xed\xfa\xcf", "\xcf\xfa\xed\xfe", "\xca\xfe\xba\xbe":
			return true
		}
	}
	return false
}

// HasCritical 报告是否存在阻止安装的严重发现。
func HasCritical(findings []Finding) bool {
	for _, f := range findings {
		if f.Severity == "critical" {
			return true
		}
	}
	return false
}

func sortFindings(findings []Finding) {
	rank := map[string]int{"critical": 0, "warn": 1, "info": 2}
	sort.SliceStable(findings, func(i, j int) bool {
		if rank[findings[i].Severity] != rank[findings[j].Severity] {
			return rank[findings[i].Severity] < rank[findings[j].Severity]
		}
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		return findings[i].RuleID < findings[j].RuleID
	})
}

// FormatFindings 把发现格式化成适合工具返回/错误信息的短文本。
func FormatFindings(findings []Finding) string {
	if len(findings) == 0 {
		return "无"
	}
	var b strings.Builder
	limit := len(findings)
	if limit > 12 {
		limit = 12
	}
	for i := 0; i < limit; i++ {
		f := findings[i]
		if i > 0 {
			b.WriteString("\n")
		}
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", loc, f.Line)
		}
		fmt.Fprintf(&b, "- [%s] %s %s：%s", f.Severity, f.RuleID, loc, f.Message)
	}
	if len(findings) > limit {
		fmt.Fprintf(&b, "\n... 另有 %d 条", len(findings)-limit)
	}
	return b.String()
}
