package schema

import (
	"path/filepath"
	"testing"

	"database/sql"

	_ "modernc.org/sqlite"
)

// TestEnableWALSetsJournalAndBusyTimeout 锁住 EnableWAL 的两个副作用。
//
// 这里必须用 SetMaxOpenConns(1)：busy_timeout 是**每连接**设置，若连接池里
// 有多条连接，QueryRow 可能落到另一条没设过的连接上，读回 0。单连接既是本
// 仓库所有 store 的现状，也是本测试想要验证的前提。
func TestEnableWALSetsJournalAndBusyTimeout(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "pragma.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	var before string
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before == "wal" {
		t.Fatalf("新库默认就已是 wal(%q)，本测试失去意义", before)
	}

	if err := EnableWAL(db); err != nil {
		t.Fatalf("EnableWAL: %v", err)
	}

	var journal string
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if journal != "wal" {
		t.Fatalf("journal_mode = %q，期望 wal", journal)
	}

	var timeout int
	if err := db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != BusyTimeoutMS {
		t.Fatalf("busy_timeout = %d，期望 %d", timeout, BusyTimeoutMS)
	}

	// 写一次并在库里查回来，确认 WAL 模式下读写都正常（-wal 边文件不阻断使用）。
	if _, err := db.Exec(`CREATE TABLE t(x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t(x) VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("count = %d，期望 1", n)
	}
}
