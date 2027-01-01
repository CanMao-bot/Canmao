package session

import (
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// ---- 静态检查：事务体内不许再碰 s.db ----
//
// conns=1 时事务独占唯一连接，事务体内任何一处走 s.db.Exec / s.db.Query
// 都会等自己，表现为永久挂起而不是报错。这条检查把"靠人记住"变成会红的测试：
// 只要某个函数体内出现 withImmediateTx（或参数是 *txConn），里面就不允许出现
// s.db 选择器。
func TestTransactionBodiesDoNotUseStoreDB(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return strings.HasSuffix(fi.Name(), ".go") && !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil || !isTransactionFunc(fn) {
					continue
				}
				checked++
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "db" {
						return true
					}
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == "s" {
						pos := fset.Position(sel.Pos())
						t.Errorf("%s:%d %s 在事务体内使用了 s.db；事务内所有语句必须走 tx（conns=1 下会死锁）",
							filepath.Base(name), pos.Line, fn.Name.Name)
					}
					return true
				})
			}
		}
	}
	if checked == 0 {
		t.Fatal("没有识别到任何事务函数，静态检查本身失效了")
	}
}

func isTransactionFunc(fn *ast.FuncDecl) bool {
	for _, field := range fn.Type.Params.List {
		star, ok := field.Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		if id, ok := star.X.(*ast.Ident); ok && id.Name == "txConn" {
			return true
		}
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "withImmediateTx" {
			found = true
		}
		return true
	})
	return found
}

// ---- 迁移崩溃恢复 ----

const legacyFixture = `CREATE TABLE sessions (key TEXT PRIMARY KEY, messages TEXT, updated_at INTEGER)`

func legacyMessages(n string) string {
	return `[{"role":"user","content":"old-` + n + `","time":1}]`
}

func seedLegacyDB(t *testing.T, dir string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "session.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(legacyFixture); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		key, msg string
		updated  int64
	}{
		{"p1001", legacyMessages("1"), 100},
		{"g2001_u3001", legacyMessages("2"), 200},
		{"p1002", legacyMessages("3"), 300},
	} {
		if _, err := db.Exec(`INSERT INTO sessions(key, messages, updated_at) VALUES(?,?,?)`, row.key, row.msg, row.updated); err != nil {
			t.Fatal(err)
		}
	}
}

func rawColumns(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		cols[name] = true
	}
	return cols
}

// TestMigrateLegacyCrashRecovery 在子进程里把迁移打断在循环中途（os.Exit，
// 不执行任何 defer / rollback，等价于 kill -9），重启后检查：
//  1. 未提交的 DDL/DML 是否整体回滚（旧 sessions 结构是否恢复、legacy 是否残留）；
//  2. 重新打开时能否完整迁移、且可安全重跑。
func TestMigrateLegacyCrashRecovery(t *testing.T) {
	if dir := os.Getenv("B7_CRASH_DIR"); dir != "" {
		migrateLegacyTestHook = func(inserted int) {
			if inserted == 2 {
				os.Exit(23)
			}
		}
		if _, err := New(dir); err == nil {
			fmt.Fprintln(os.Stderr, "迁移意外完成，崩溃点没有命中")
		}
		os.Exit(24)
	}

	dir := t.TempDir()
	seedLegacyDB(t, dir)

	cmd := exec.Command(os.Args[0], "-test.run=^TestMigrateLegacyCrashRecovery$", "-test.count=1")
	cmd.Env = append(os.Environ(), "B7_CRASH_DIR="+dir)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 23 {
		t.Fatalf("子进程应在迁移中途被终止(exit 23)，实际 err=%v out=%s", err, out)
	}

	// 崩溃后的原始库状态：这就是 DDL 事务语义的实测点。
	raw, err := sql.Open("sqlite", filepath.Join(dir, "session.db"))
	if err != nil {
		t.Fatal(err)
	}
	afterCrash := rawColumns(t, raw, "sessions")
	legacyAfterCrash := rawColumns(t, raw, "sessions_legacy")
	raw.Close()
	t.Logf("崩溃后原始状态: sessions 列=%v, sessions_legacy 存在=%v", sortedKeys(afterCrash), len(legacyAfterCrash) > 0)
	if !afterCrash["key"] {
		t.Errorf("DDL 未回滚：崩溃后 sessions 不再是旧结构，列=%v", sortedKeys(afterCrash))
	}
	if len(legacyAfterCrash) != 0 {
		t.Errorf("RENAME 未被回滚：崩溃后残留 sessions_legacy，列=%v", sortedKeys(legacyAfterCrash))
	}

	// 重新启动必须完成迁移且不丢数据。
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrated(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// 再次启动：幂等，不重复插入。
	again, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	assertMigrated(t, again)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func assertMigrated(t *testing.T, s *Store) {
	t.Helper()
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("迁移后会话数=%d, want 3", count)
	}
	for _, tc := range []struct {
		scope, gid, uid, want string
	}{
		{"private", "", "1001", "old-1"},
		{"group", "2001", "3001", "old-2"},
		{"private", "", "1002", "old-3"},
	} {
		ses, err := s.GetCurrent(tc.scope, tc.gid, tc.uid, "")
		if err != nil {
			t.Fatal(err)
		}
		if !ses.BelongsTo(tc.scope, tc.gid, tc.uid) {
			t.Fatalf("当前会话归属错误: %+v", ses)
		}
		if len(ses.Messages) != 1 || ses.Messages[0].Content != tc.want {
			t.Fatalf("%s/%s/%s 消息未迁移: %+v", tc.scope, tc.gid, tc.uid, ses.Messages)
		}
	}
	var legacy int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sessions_legacy'`).Scan(&legacy); err != nil {
		t.Fatal(err)
	}
	if legacy != 0 {
		t.Fatal("迁移完成后 sessions_legacy 必须删除")
	}
}

// TestMigrateLegacyRecoversFromHalfMigratedDatabase 覆盖旧代码（无事务）留下的
// "新旧两表并存、新表只复制了一部分"状态：判定条件必须命中，且不能重复插入。
func TestMigrateLegacyRecoversFromHalfMigratedDatabase(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "session.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(legacyFixture); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		key, msg string
		updated  int64
	}{
		{"p1001", legacyMessages("1"), 100},
		{"g2001_u3001", legacyMessages("2"), 200},
		{"p1002", legacyMessages("3"), 300},
	} {
		if _, err := db.Exec(`INSERT INTO sessions(key, messages, updated_at) VALUES(?,?,?)`, row.key, row.msg, row.updated); err != nil {
			t.Fatal(err)
		}
	}
	// 模拟旧代码崩在 RENAME 之后、循环 INSERT 中途：legacy 保留全量，
	// 新 sessions 只写进了第一条。
	if _, err := db.Exec(`ALTER TABLE sessions RENAME TO sessions_legacy`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(sessionTables["sessions"]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(sessionTables["session_state"]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions(scope,group_id,user_id,title,messages,created_at,updated_at) VALUES('private','','1001','',?,100,100)`, legacyMessages("1")); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	assertMigrated(t, s)
}

// ---- 事务原子性 ----

// TestCreateIsAtomicWhenStateWriteFails 用触发器让第二条语句失败：
// 第一条 INSERT 必须随事务回滚，不能留下孤儿会话。
func TestCreateIsAtomicWhenStateWriteFails(t *testing.T) {
	s := newStore(t)
	if _, err := s.db.Exec(`CREATE TRIGGER b7_fail_state BEFORE INSERT ON session_state
		BEGIN SELECT RAISE(ABORT, 'b7 forced failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("private", "", "9", "x"); err == nil {
		t.Fatal("session_state 写入失败时 Create 必须返回错误")
	}
	var sessions, states int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM session_state`).Scan(&states); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 || states != 0 {
		t.Fatalf("事务未回滚: sessions=%d session_state=%d", sessions, states)
	}
	if _, err := s.db.Exec(`DROP TRIGGER b7_fail_state`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("private", "", "9", "x"); err != nil {
		t.Fatal(err)
	}
}

// ---- 跨 Store 实例：同一 db 文件，各自一个连接池 ----

func openTwoStores(t *testing.T, dir string) (*Store, *Store) {
	t.Helper()
	a, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	b, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return a, b
}

// TestGetCurrentHasSingleWinnerAcrossStores 把 B5 里"只有跨进程才炸"的
// check-then-create 变成可复现用例：两个 Store 同时 GetCurrent，只能产生
// 一个会话、一个当前指针，不能有孤儿行。
func TestGetCurrentHasSingleWinnerAcrossStores(t *testing.T) {
	dir := t.TempDir()
	a, b := openTwoStores(t, dir)
	for round := 0; round < 5; round++ {
		gid := fmt.Sprintf("%d", 40+round)
		const workers = 8
		start := make(chan struct{})
		ids := make([]int64, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				st := a
				if i%2 == 1 {
					st = b
				}
				ses, err := st.GetCurrent("group", gid, "", "并发会话")
				if err != nil {
					errs[i] = err
					return
				}
				ids[i] = ses.ID
			}(i)
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d worker %d: %v", round, i, err)
			}
		}
		winner := ids[0]
		for i, id := range ids {
			if id != winner {
				t.Fatalf("round %d: 出现了多个会话 id %v", round, ids)
			}
			if id == 0 {
				t.Fatalf("round %d worker %d 未返回会话", round, i)
			}
		}
		var sessions, orphans int
		if err := a.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE scope='group' AND group_id=?`, gid).Scan(&sessions); err != nil {
			t.Fatal(err)
		}
		if sessions != 1 {
			t.Fatalf("round %d: 产生 %d 个会话", round, sessions)
		}
		if err := a.db.QueryRow(`SELECT COUNT(*) FROM sessions s LEFT JOIN session_state st
			ON st.current_id=s.id WHERE s.scope='group' AND s.group_id=? AND st.current_id IS NULL`, gid).Scan(&orphans); err != nil {
			t.Fatal(err)
		}
		if orphans != 0 {
			t.Fatalf("round %d: 有 %d 个孤儿会话", round, orphans)
		}
		var current int64
		if err := a.db.QueryRow(`SELECT current_id FROM session_state WHERE scope='group' AND group_id=?`, gid).Scan(&current); err != nil {
			t.Fatal(err)
		}
		if current != winner {
			t.Fatalf("round %d: current_id=%d, want %d", round, current, winner)
		}
	}
}

// ---- Append 的 revision CAS ----

// TestAppendKeepsConcurrentMessagesAcrossStores 两个 Store 同时追加：
// 任何一条消息都不能被"读全量再写回"覆盖掉。
func TestAppendKeepsConcurrentMessagesAcrossStores(t *testing.T) {
	dir := t.TempDir()
	a, b := openTwoStores(t, dir)
	ses, err := a.Create("group", "77", "", "并发追加")
	if err != nil {
		t.Fatal(err)
	}
	const perStore = 12
	var wg sync.WaitGroup
	errCh := make(chan error, perStore*2)
	work := func(st *Store, tag string) {
		defer wg.Done()
		for i := 0; i < perStore; i++ {
			msg := Message{Role: "user", Content: fmt.Sprintf("%s-%d", tag, i), Time: int64(i)}
			if err := st.Append(ses.ID, []Message{msg}, 0); err != nil {
				errCh <- fmt.Errorf("%s-%d: %w", tag, i, err)
				return
			}
		}
	}
	wg.Add(2)
	go work(a, "a")
	go work(b, "b")
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	got, err := a.Get(ses.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != perStore*2 {
		t.Fatalf("追加后消息数=%d, want %d（存在丢更新）", len(got.Messages), perStore*2)
	}
	if got.Revision != int64(perStore*2) {
		t.Fatalf("revision=%d, want %d", got.Revision, perStore*2)
	}
	seen := map[string]bool{}
	for _, m := range got.Messages {
		seen[m.Content] = true
	}
	if len(seen) != perStore*2 {
		t.Fatalf("出现重复或缺失消息：唯一内容=%d", len(seen))
	}
}

// TestAppendCASRespectsWindow 冲突重试后仍必须按窗口裁剪，不能因为重试把窗口丢掉。
func TestAppendCASRespectsWindow(t *testing.T) {
	s := newStore(t)
	ses, err := s.Create("private", "", "88", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := s.Append(ses.ID, []Message{{Role: "user", Content: fmt.Sprintf("m%d", i), Time: int64(i)}}, 3); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Get(ses.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 3 || got.Messages[0].Content != "m2" || got.Messages[2].Content != "m4" {
		t.Fatalf("窗口裁剪错误: %+v", got.Messages)
	}
}
