package session

import (
	"testing"
)

// TestNewEnablesWALAndKeepsSingleConn 锁住 B5 的两个决定：
//   - 会话库必须跑在 WAL 上（否则每次提交回到 13ms 的回滚日志路径）；
//   - 连接数保持 1。放开连接数对写入零收益（所有写在 s.mu 后面串行），
//     却会让 busy_timeout 只对池里一条连接生效，写锁被占时其余连接立即
//     SQLITE_BUSY。真要放开，必须先把 busy_timeout 挪进 DSN。
func TestNewEnablesWALAndKeepsSingleConn(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	var journal string
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if journal != "wal" {
		t.Fatalf("journal_mode = %q，期望 wal", journal)
	}

	var timeout int
	if err := s.db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != 5000 {
		t.Fatalf("busy_timeout = %d，期望 5000", timeout)
	}

	if got := s.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxOpenConnections = %d，B5 结论是保持 1（见该行注释）", got)
	}
}
