// Package testpolicy 用机器规则拦住“用绝对墙钟等待断言行为”的测试写法。
//
// 背景: B5/C1 的 owner 用例和 B10 的 autonote 用例都因为
// “for + time.Sleep + time.Now 截止时间”在全量并行时抖动。规则不写在文档里
// 靠自觉, 而是遍历仓库所有 _test.go 的 AST:
//  1. 循环体里出现 time.Sleep, 且循环内出现 time.Now/Since/Until
//     （典型的轮询截止时间）;
//  2. 用 time.Since(...) 或由它赋值的变量与 duration 做大小比较
//     （典型的“必须在 100ms 内返回”断言）。
//
// 既有历史用例暂列在 legacyAllowlist 中; 新代码一旦引入同类写法就会失败。
// 修掉一个旧用例时请同步把计数减到 0 或删除条目。
package testpolicy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// legacyAllowlist 是 B10 之前已经存在的同类写法, 按“文件 -> 允许条数”登记。
// 只允许减少, 不允许为新文件新增条目。
var legacyAllowlist = map[string]int{
	"adapter/qqbot_test.go":                 1, // 等待后台刷新 bot_state 缓存
	"services/ai/promptstore_test.go":       2, // 等待热加载防抖
	"services/ai/subagent_test.go":          3, // 后台 spawn 返回耗时 + 轮询完成
	"services/subagent/manager_test.go":     3, // spawn 返回耗时 + 排队调度轮询
	"services/ai/client_retry_test.go":      1, // 断言重试不等待
	"services/ai/group_environment_test.go": 1, // 断言缓存命中不等待
	"services/ai/security_test.go":          1, // 等待审批登记, 后续应改为审批事件通道
}

type violation struct {
	path string
	line int
	kind string
}

func TestNoWallClockBehaviorAssertions(t *testing.T) {
	root := repoRoot(t)
	var violations []violation
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "data" || name == "vendor" || name == "node_modules") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		found, err := scanFile(path, root)
		if err != nil {
			return err
		}
		violations = append(violations, found...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	byFile := map[string][]violation{}
	for _, v := range violations {
		byFile[v.path] = append(byFile[v.path], v)
	}
	var problems []string
	for path, found := range byFile {
		allowed := legacyAllowlist[path]
		if len(found) > allowed {
			sort.Slice(found, func(i, j int) bool { return found[i].line < found[j].line })
			for _, v := range found {
				problems = append(problems, v.path+":"+itoa(v.line)+": "+v.kind)
			}
			problems = append(problems, "  -> "+path+" 现有 "+itoa(len(found))+" 处, 基线允许 "+itoa(allowed)+" 处")
		}
	}
	if len(problems) > 0 {
		t.Fatalf("禁止用绝对墙钟等待断言行为（改用 channel / fake clock 同步）:\n%s", strings.Join(problems, "\n"))
	}
}

// 自检: 规则必须真的能拦住新写法, 而不是只在仓库当前状态下空跑通过。
func TestPolicyDetectsNewViolations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad_test.go")
	src := `package bad

import (
	"testing"
	"time"
)

func TestBadPolling(t *testing.T) {
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
}

func TestBadElapsed(t *testing.T) {
	start := time.Now()
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("too slow")
	}
}
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := scanFile(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) < 2 {
		t.Fatalf("静态规则没有拦住新写法: %+v", found)
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试源文件")
	}
	root, err := filepath.Abs(filepath.Join(filepath.Dir(file), "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("仓库根定位失败: %v", err)
	}
	return root
}

func scanFile(path, root string) ([]violation, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	rel = filepath.ToSlash(rel)
	var out []violation
	// 1) 轮询循环: for { time.Sleep(...); ...time.Now()/Since()/Until()... }
	ast.Inspect(file, func(n ast.Node) bool {
		var body *ast.BlockStmt
		switch loop := n.(type) {
		case *ast.ForStmt:
			body = loop.Body
			if !loopHasClock(loop) {
				return true
			}
		case *ast.RangeStmt:
			body = loop.Body
			if !loopHasClock(loop) {
				return true
			}
		default:
			return true
		}
		line := sleepLineIn(fset, body)
		if line > 0 {
			out = append(out, violation{path: rel, line: line, kind: "轮询循环: time.Sleep + 墙钟截止时间"})
		}
		return true
	})
	// 2) 耗时阈值: time.Since(x) > 100*time.Millisecond / elapsed > time.Second
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			return true
		}
		elapsed := map[string]bool{}
		ast.Inspect(fn.Body, func(inner ast.Node) bool {
			assign, ok := inner.(*ast.AssignStmt)
			if !ok || len(assign.Lhs) != len(assign.Rhs) {
				return true
			}
			for i, lhs := range assign.Lhs {
				id, ok := lhs.(*ast.Ident)
				if ok && isElapsedExpr(assign.Rhs[i], elapsed) {
					elapsed[id.Name] = true
				}
			}
			return true
		})
		ast.Inspect(fn.Body, func(inner ast.Node) bool {
			bin, ok := inner.(*ast.BinaryExpr)
			if !ok || (bin.Op != token.GTR && bin.Op != token.GEQ && bin.Op != token.LSS && bin.Op != token.LEQ) {
				return true
			}
			if (isElapsedExpr(bin.X, elapsed) && isDurationExpr(bin.Y)) ||
				(isElapsedExpr(bin.Y, elapsed) && isDurationExpr(bin.X)) {
				out = append(out, violation{path: rel, line: fset.Position(bin.Pos()).Line, kind: "耗时阈值: time.Since/elapsed 与 duration 比较"})
			}
			return true
		})
		return true
	})
	return out, nil
}

func loopHasClock(loop ast.Node) bool {
	has := false
	ast.Inspect(loop, func(n ast.Node) bool {
		if isTimeCall(n, "Now", "Since", "Until") {
			has = true
			return false
		}
		return true
	})
	return has
}

func sleepLineIn(fset *token.FileSet, body *ast.BlockStmt) int {
	line := 0
	if body == nil {
		return 0
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if line == 0 && isTimeCall(n, "Sleep") {
			if call, ok := n.(*ast.CallExpr); ok {
				line = fset.Position(call.Pos()).Line
			}
		}
		return true
	})
	return line
}

func isTimeCall(n ast.Node, names ...string) bool {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || id.Name != "time" {
		return false
	}
	for _, name := range names {
		if sel.Sel.Name == name {
			return true
		}
	}
	return false
}

func isElapsedExpr(e ast.Expr, elapsed map[string]bool) bool {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return isElapsedExpr(x.X, elapsed)
	case *ast.Ident:
		return elapsed[x.Name]
	case *ast.CallExpr:
		if isTimeCall(x, "Since") {
			return true
		}
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			switch sel.Sel.Name {
			case "Milliseconds", "Microseconds", "Nanoseconds", "Seconds", "Minutes", "Hours":
				return isElapsedExpr(sel.X, elapsed)
			}
		}
	}
	return false
}

func isDurationExpr(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return isDurationExpr(x.X)
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		if !ok || id.Name != "time" {
			return false
		}
		switch x.Sel.Name {
		case "Nanosecond", "Microsecond", "Millisecond", "Second", "Minute", "Hour":
			return true
		}
	case *ast.BinaryExpr:
		if x.Op == token.MUL || x.Op == token.QUO {
			return isDurationExpr(x.X) || isDurationExpr(x.Y)
		}
	}
	return false
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
