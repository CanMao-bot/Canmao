package ai

import (
	"regexp"
	"strings"
)

// B23 ④：goal 的验收不能只看“构建返回 0”。
//
// 真机证据：`crates/la-model/src/lib.rs` 只有 9 行 181 B，可 `cargo build`
// 对空壳 crate 同样返回 0，于是子代理每轮都报“验收通过”。B22 已经拦住了
// “自己写脚本自己过”，这里补上另一半：如果全部验收检查都只是构建/编译类
// 命令、没有任何内容断言（行数、符号/文本存在等），就判“检查过松”，
// 不足以证明完成。判定在程序侧，不靠提示词自觉。

type goalCheckClass int

const (
	// goalCheckOther 是既不是纯构建、也不是明确内容断言的命令（例如外部脚本）。
	goalCheckOther goalCheckClass = iota
	// goalCheckBuild 是只证明“能编译”的命令。
	goalCheckBuild
)

// goalBuildPatterns 只收录“成功也只说明能编译”的命令。
// 刻意不收录 cargo test / go test / pytest：它们本身就是内容级证据。
var goalBuildPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bcargo\s+(build|check|clippy)\b`),
	regexp.MustCompile(`(?i)(^|[\\/&\s])go\s+(build|vet)\b`),
	regexp.MustCompile(`(?i)(^|[\\/&\s])(rustc|javac|gcc|g\+\+|clang(\+\+)?|zig\s+build|swift\s+build)\b`),
	regexp.MustCompile(`(?i)\b(npm|pnpm|yarn|bun)\s+(run\s+)?build\b`),
	regexp.MustCompile(`(?i)(^|[\\/&\s])tsc\b`),
	regexp.MustCompile(`(?i)(^|[\\/&\s])(make|ninja|msbuild)\b`),
	regexp.MustCompile(`(?i)\bcmake\s+--build\b`),
	regexp.MustCompile(`(?i)\bdotnet\s+build\b`),
	regexp.MustCompile(`(?i)\bmvn\b[^\n]*\b(compile|package)\b`),
	regexp.MustCompile(`(?i)\b(gradle|gradlew)\b[^\n]*\bbuild\b`),
}

// goalContentPatterns 是“真的检查了内容”的信号：文本/符号检索、行数、
// 文件存在、差异比较、测试运行、显式断言。
var goalContentPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(grep|rg|ag|ack|findstr|select-string|sls)\b`),
	regexp.MustCompile(`(?i)\b(wc\s+-l|measure-object|get-content|test-path|get-item|get-childitem|stat)\b`),
	regexp.MustCompile(`(?i)\b(diff|fc|compare-object|git\s+diff|git\s+show)\b`),
	regexp.MustCompile(`(?i)(^|[\\/&\s])find\b`),
	regexp.MustCompile(`(?i)\b(go\s+test|cargo\s+test|npm\s+test|pnpm\s+test|yarn\s+test|pytest|jest|vitest|dotnet\s+test)\b`),
	regexp.MustCompile(`(?i)\b(make|mvn|gradle|gradlew|npm|pnpm|yarn|bun)\b[^\n]*\b(test|spec)\b`),
	regexp.MustCompile(`(?i)\b(assert|should|expect|require)\b`),
	regexp.MustCompile(`(?i)(-match|-notmatch|-eq|-ne|-contains|-notcontains|-like)\b`),
}

// classifyGoalCheck 把一条验收命令分成“构建类”和“其它（含内容断言）”。
// 内容断言优先：`cargo build && grep -c ...` 这种组合是真正的验收。
func classifyGoalCheck(command string) goalCheckClass {
	lower := strings.TrimSpace(command)
	if lower == "" {
		return goalCheckOther
	}
	for _, pattern := range goalContentPatterns {
		if pattern.MatchString(lower) {
			return goalCheckOther
		}
	}
	for _, pattern := range goalBuildPatterns {
		if pattern.MatchString(lower) {
			return goalCheckBuild
		}
	}
	return goalCheckOther
}

// goalChecksOnlyBuild 判断一整组验收检查是否全部只是构建/编译类。
func goalChecksOnlyBuild(checks []string) bool {
	if len(checks) == 0 {
		return false
	}
	for _, command := range checks {
		if classifyGoalCheck(command) != goalCheckBuild {
			return false
		}
	}
	return true
}
