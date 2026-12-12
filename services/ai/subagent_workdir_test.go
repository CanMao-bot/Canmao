package ai

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gobot/core"
	workspacestore "gobot/store/workspace"
)

// workDirFixture 构造“已启用工作区”的服务，返回主人会话上下文与会话根。
func workDirFixture(t *testing.T) (*Service, context.Context, string) {
	t.Helper()
	s := securityFixture(t)
	ws, err := workspacestore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	s.SetWorkspaces(ws)
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", "workdir"))
	root, err := s.subagentWorkDir(ctx, "")
	if err != nil || root == "" {
		t.Fatalf("会话根解析失败: dir=%q err=%v", root, err)
	}
	return s, ctx, root
}

// projectDir 造一个带标志文件的“真实仓库”。
func projectDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname=\"x\""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "lib.rs"), []byte("pub fn x() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// B23 ①：主人/管理员可以用绝对路径指向会话根之外的仓库。
func TestWorkDirPrivilegedAbsoluteOutsideSession(t *testing.T) {
	s, ctx, root := workDirFixture(t)
	repo := projectDir(t)

	got, err := s.subagentWorkDir(ctx, repo)
	if err != nil {
		t.Fatalf("主人指定外部仓库被拒: %v", err)
	}
	want, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("解析结果 = %q, want %q", got, want)
	}
	if !s.workDirOutsideSession(root, got) {
		t.Fatal("该目录应当被判定为会话根之外")
	}
}

// B23 ①：普通用户一条都不许放松 —— 绝对路径仍锁在会话根内。
func TestWorkDirMemberCannotLeaveSession(t *testing.T) {
	s, _, _ := workDirFixture(t)
	memberCtx := core.WithEvent(context.Background(), securityEvent("3", "", "workdir"))
	repo := projectDir(t)

	if _, err := s.subagentWorkDir(memberCtx, repo); err == nil {
		t.Fatal("普通用户指向会话根外必须被拒")
	} else if !strings.Contains(err.Error(), "不在允许的工作区内") {
		t.Fatalf("拒绝原因应说明越界: %v", err)
	}
}

// B23 ①：显式指定的空目录一律拒绝派发（防“空房间验收通过”）。
func TestWorkDirEmptyIsRejected(t *testing.T) {
	s, ctx, root := workDirFixture(t)
	empty := t.TempDir()
	if _, err := s.subagentWorkDir(ctx, empty); err == nil {
		t.Fatal("空目录必须被拒")
	} else if !strings.Contains(err.Error(), "目录存在但为空") {
		t.Fatalf("错误必须写清空目录: %v", err)
	}

	// 会话根内的空子目录同样拒绝（主人和普通用户都一样）。
	if err := os.MkdirAll(filepath.Join(root, "empty-sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.subagentWorkDir(ctx, "empty-sub"); err == nil {
		t.Fatal("会话根内的空目录必须被拒")
	}
	memberCtx := core.WithEvent(context.Background(), securityEvent("3", "", "workdir"))
	if _, err := s.subagentWorkDir(memberCtx, "empty-sub"); err == nil {
		t.Fatal("普通用户的空目录同样必须被拒")
	}

	// 未指定 workdir 时沿用会话根，行为不变（避免把默认路径也判死）。
	if dir, err := s.subagentWorkDir(ctx, ""); err != nil || dir != root {
		t.Fatalf("默认工作目录行为不应改变: dir=%q err=%v", dir, err)
	}
}

// B23 ①：会话根之外还必须像“真实项目”，否则要显式跳过。
func TestWorkDirOutsideSessionRequiresMarkerUnlessAllowed(t *testing.T) {
	s, ctx, _ := workDirFixture(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := s.subagentWorkDir(ctx, dir); err == nil {
		t.Fatal("没有项目标志文件的外部目录应被拒")
	} else if !strings.Contains(err.Error(), "项目标志文件") {
		t.Fatalf("错误必须说明缺标志文件: %v", err)
	}

	got, err := s.subagentWorkDirWith(ctx, dir, subagentWorkDirOptions{AllowUnmarked: true})
	if err != nil {
		t.Fatalf("显式跳过标志文件检查后应可用: %v", err)
	}
	want, _ := filepath.EvalSymlinks(dir)
	if got != want {
		t.Fatalf("解析结果 = %q, want %q", got, want)
	}
}

// B23 ①：符号链接一律拒绝，且校验发生在审批/派发之前。
func TestWorkDirRejectsSymlink(t *testing.T) {
	s, ctx, _ := workDirFixture(t)
	real := projectDir(t)
	link := filepath.Join(t.TempDir(), "link-repo")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("本机应支持创建符号链接: %v", err)
	}

	if _, err := s.subagentWorkDir(ctx, link); err == nil {
		t.Fatal("符号链接工作目录必须被拒")
	} else if !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("错误必须说明符号链接: %v", err)
	}
}

// B23 ①：日志只打是否越界与路径哈希，绝不出现绝对路径。
func TestWorkDirLogMasksAbsolutePaths(t *testing.T) {
	repo := projectDir(t)
	masked := maskWorkDir(repo)
	if masked == repo || strings.Contains(masked, filepath.VolumeName(repo)) {
		t.Fatalf("绝对路径未脱敏: %q", masked)
	}
	if !strings.HasPrefix(masked, "#") || len(masked) != 9 {
		t.Fatalf("脱敏形式应为 #+8 位哈希: %q", masked)
	}
	if maskWorkDir("") != "default" {
		t.Fatalf("空值应标为 default")
	}
	if maskWorkDir("sub") != "sub" {
		t.Fatalf("相对路径应原样保留")
	}
}

// B23 ①：空目录在工具回调层就被拒，任务不会被创建。
func TestSpawnRejectsEmptyWorkDirBeforeQueueing(t *testing.T) {
	s, ctx, _ := workDirFixture(t)
	startServiceSubagents(t, s)
	empty := t.TempDir()

	out, err := s.spawnSubagentCallback(ctx, map[string]interface{}{
		"task":       "在空目录里补完 la-model",
		"workdir":    empty,
		"background": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "工作目录不可用") || !strings.Contains(out, "目录存在但为空") {
		t.Fatalf("回调必须明确拒绝空目录: %s", out)
	}
	if taskIDFrom(out) != "" {
		t.Fatalf("空目录不应创建任务: %s", out)
	}
	if stats := s.subagents.Stats(); stats.Submitted != 0 {
		t.Fatalf("空目录不应有任何提交: %+v", stats)
	}
}
