package ai

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"
)

// B22 ③：验收脚本不许由被验收方编写。
//
// 真机事故 C 的步骤很清楚：verify-003b.ps1 是子代理 step 12/16 自己 write_file
// 写出来的，step 13/17 又拿它当验收依据。bot 自己的总结是"等于让它自己给自己
// 打分，它还顺手交了白卷"——cargo build 对空壳 crate 也返回 0。
//
// 判定必须在程序侧：这里记录本次任务里子代理亲手写出的脚本路径，judgeGoal
// 一旦发现验收命令引用这些文件，直接判"自评，未采信"，连跑都不跑。

// scriptExtensions 是需要当作"检查脚本"看待的扩展名。不把 .md/.json/.txt
// 算进来：那些常常是任务本身要产出的数据文件，用它当误判依据会冤枉正常验收。
var scriptExtensions = []string{
	".ps1", ".psm1", ".sh", ".bash", ".bat", ".cmd",
	".py", ".pl", ".rb", ".js", ".mjs", ".cjs", ".ts",
}

// writeVerbPattern 是 shell 里"生成文件"的动词。只有出现了这些动词（或 > 重定向）
// 才会把命令里的脚本文件名记成"自己写的"。
var writeVerbPattern = regexp.MustCompile(`(?i)^(set-content|out-file|add-content|new-item|tee-object|copy-item|cp|sc|ac|ni|tee)$`)

func normalizeWrittenPath(p string) string {
	p = strings.TrimSpace(strings.Trim(p, `"'`))
	p = strings.ReplaceAll(p, "\\", "/")
	return strings.ToLower(path.Clean(p))
}

func isScriptPath(p string) bool {
	lower := strings.ToLower(strings.TrimSpace(p))
	if strings.HasSuffix(lower, "_test.go") {
		return true
	}
	for _, ext := range scriptExtensions {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// noteSelfWritten 把这次工具调用写出的脚本记进集合。
func noteSelfWritten(selfWritten map[string]bool, tc ToolCall) {
	if selfWritten == nil {
		return
	}
	for _, p := range writtenPaths(tc) {
		if normalized := normalizeWrittenPath(p); normalized != "" && normalized != "." {
			selfWritten[normalized] = true
		}
	}
}

// writtenPaths 从一次工具调用里提取"被写出的路径"。
func writtenPaths(tc ToolCall) []string {
	var args map[string]interface{}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return nil
	}
	switch tc.Function.Name {
	case "write_file":
		return []string{strArg(args, "path")}
	case "workspace_manage":
		switch strings.ToLower(strings.TrimSpace(strArg(args, "action"))) {
		case "write":
			return []string{strArg(args, "path")}
		case "move", "copy":
			return []string{strArg(args, "target")}
		}
	case "run_command":
		return shellWrittenScripts(strArg(args, "command"))
	}
	return nil
}

// shellWrittenScripts 从 shell 命令里认出"这条命令会生成的脚本文件"。
// 只处理写文件动词之后的脚本名，避免把 `pwsh -File verify.ps1`（读）误记成写。
func shellWrittenScripts(command string) []string {
	if strings.TrimSpace(command) == "" {
		return nil
	}
	tokens := strings.Fields(command)
	verbAt := -1
	for i, token := range tokens {
		if writeVerbPattern.MatchString(strings.Trim(token, `"';|&`)) {
			verbAt = i
			break
		}
	}
	if verbAt < 0 {
		return nil
	}
	var out []string
	for _, token := range tokens[verbAt+1:] {
		cleaned := strings.Trim(token, `"',;|&`)
		cleaned = strings.TrimLeft(cleaned, "-")
		if i := strings.IndexAny(cleaned, ":="); i > 0 && i < len(cleaned)-1 {
			cleaned = cleaned[i+1:]
		}
		if isScriptPath(cleaned) {
			out = append(out, cleaned)
		}
	}
	return out
}

// selfAuthoredCheck 判断验收命令是否引用了被验收方自己写的脚本。
// 命中返回被引用的路径，用于在结论里写清"哪个脚本是自评"。
func selfAuthoredCheck(command string, selfWritten map[string]bool) (string, bool) {
	if len(selfWritten) == 0 {
		return "", false
	}
	lower := strings.ToLower(command)
	for written := range selfWritten {
		if !isScriptPath(written) {
			continue
		}
		base := path.Base(written)
		if base == "" || base == "." || base == "/" {
			continue
		}
		if strings.Contains(lower, written) || strings.Contains(lower, base) {
			return written, true
		}
	}
	return "", false
}
