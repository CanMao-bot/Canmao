package file

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gobot/core"
)

// 本轮刚生成(外部工具直接写入 data/files/<scope>/)的文件不在启动时的索引里,
// 主人用裸名也必须能取到。
func TestOwnerBareNameFindsFileCreatedAfterStartup(t *testing.T) {
	m, _, _, fc := newTestManager(t)
	owner := "1000001"
	dir := filepath.Join(m.dir, "private_"+owner)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "crop_window.png")
	if err := os.WriteFile(path, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := core.WithEvent(context.Background(), &core.Event{DetailType: "private", UserID: owner})

	got, err := m.resolveFor(ctx, "crop_window.png")
	if err != nil {
		t.Fatalf("裸名解析失败: %v", err)
	}
	if got != path {
		t.Fatalf("解析到 %q, want %q", got, path)
	}

	var cb func(ctx context.Context, args map[string]interface{}) (string, error)
	for _, tool := range m.Tools() {
		if tool.Function.Name == "send_file" {
			cb = tool.Callback
		}
	}
	if cb == nil {
		t.Fatal("未找到 send_file 工具")
	}
	if _, err := cb(ctx, map[string]interface{}{"name": "crop_window.png"}); err != nil {
		t.Fatal(err)
	}
	if len(fc.privateFiles) != 1 || fc.privateFiles[0] != "crop_window.png" {
		t.Fatalf("私聊发送记录 = %v, want [crop_window.png]", fc.privateFiles)
	}
}

// 索引刷新不能是"每次调用都全量 WalkDir": 命中零扫描, 同名 miss 只扫一次。
func TestIndexRefreshCountsProveNotEveryCallScans(t *testing.T) {
	m, _, _, _ := newTestManager(t)
	dir := filepath.Join(m.dir, "private_3")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	startup := m.indexScanCount()
	if startup != 1 {
		t.Fatalf("启动扫描次数 = %d, want 1", startup)
	}
	if got, err := m.ResolvePath("a.txt"); err != nil || filepath.Base(got) != "a.txt" {
		t.Fatalf("ResolvePath(a.txt) = %q, %v", got, err)
	}
	afterMiss := m.indexScanCount()
	if afterMiss != startup+1 {
		t.Fatalf("首次 miss 后扫描次数 = %d, want %d", afterMiss, startup+1)
	}
	// 命中索引的调用不再扫描; 同一个名字连续 miss 也只扫一次(负缓存)。
	for i := 0; i < 3; i++ {
		if _, err := m.ResolvePath("a.txt"); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ResolvePath("b.txt"); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.indexScanCount(); got != afterMiss {
		t.Fatalf("命中索引时不应重扫: %d -> %d", afterMiss, got)
	}
	for i := 0; i < 3; i++ {
		if _, err := m.ResolvePath("missing.txt"); err == nil {
			t.Fatal("不存在的文件应报错")
		}
	}
	if got := m.indexScanCount(); got != afterMiss+1 {
		t.Fatalf("同名 miss 只应重扫一次: 次数 = %d, want %d", got, afterMiss+1)
	}
}

// 主人自己会话语义优先: 同名文件在别人的范围里时, 裸名取当前会话目录里的那份。
func TestOwnerBareNamePrefersOwnScope(t *testing.T) {
	m, _, _, _ := newTestManager(t)
	owner := "1000001"
	ownDir := filepath.Join(m.dir, "private_"+owner)
	otherDir := filepath.Join(m.dir, "private_100")
	for _, dir := range []string{ownDir, otherDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	own := filepath.Join(ownDir, "same.txt")
	if err := os.WriteFile(own, []byte("own"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, "same.txt"), []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := core.WithEvent(context.Background(), &core.Event{DetailType: "private", UserID: owner})
	got, err := m.resolveFor(ctx, "same.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got != own {
		t.Fatalf("解析到 %q, want %q", got, own)
	}
}

// 绝对路径行为保持不变, 报错要带尝试过的候选路径。
func TestResolveOwnerAbsolutePathAndErrorCandidates(t *testing.T) {
	m, _, _, _ := newTestManager(t)
	dir := filepath.Join(m.dir, "private_3")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(dir, "abs.txt")
	if err := os.WriteFile(abs, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := m.ResolvePath(abs); err != nil || got != abs {
		t.Fatalf("ResolvePath(abs) = %q, %v", got, err)
	}
	_, err := m.ResolvePath("ghost.txt")
	if err == nil {
		t.Fatal("不存在的文件应报错")
	}
	for _, candidate := range []string{"ghost.txt", filepath.Join(m.dir, "ghost.txt")} {
		if !strings.Contains(err.Error(), candidate) {
			t.Fatalf("报错缺少候选路径 %q: %v", candidate, err)
		}
	}
}
