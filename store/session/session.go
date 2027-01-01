package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"gobot/store/schema"
)

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Time    int64  `json:"time"`
}

type Session struct {
	ID        int64
	Scope     string
	GroupID   string
	UserID    string
	Title     string
	Summary   string
	Mode      string // work|code; 空串表示使用配置默认值
	Messages  []Message
	CreatedAt int64
	UpdatedAt int64
	Revision  int64
}

type Store struct {
	db *sql.DB
	mu sync.Mutex
}

// migrateLegacyTestHook 是崩溃恢复测试的中断点注入，生产路径恒为 nil。
// 参数是本次事务内已处理（新插入）的旧会话行数。
var migrateLegacyTestHook func(inserted int)

// queryer 是 *sql.DB、*sql.Conn 与 *txConn 的共同读取/写入子集。
// 事务体内必须把 tx 传进来，不能回落到 s.db：conns=1 时事务独占唯一连接，
// 任何走 s.db 的语句都会等自己，直接死锁。
type queryer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// txConn 是一个显式 BEGIN IMMEDIATE 的事务。
//
// 不用 s.db.Begin(): 它发的是 deferred BEGIN，先读后写时两个进程都能通过
// 第一次 SELECT，第二个进程在升级写锁时才拿到 SQLITE_BUSY，而且它读到的
// 是旧快照，重试必须整段重来。BEGIN IMMEDIATE 在进入事务时就拿写锁，
// 把跨进程冲突前移到事务起点，由 busy_timeout 统一退避。
type txConn struct {
	ctx  context.Context
	conn *sql.Conn
}

func (s *Store) withImmediateTx(fn func(tx *txConn) error) (err error) {
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		conn.Close()
		return err
	}
	tx := &txConn{ctx: ctx, conn: conn}
	done := false
	defer func() {
		if !done {
			_ = tx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	done = true
	return nil
}

func (t *txConn) Exec(query string, args ...any) (sql.Result, error) {
	return t.conn.ExecContext(t.ctx, query, args...)
}

func (t *txConn) Query(query string, args ...any) (*sql.Rows, error) {
	return t.conn.QueryContext(t.ctx, query, args...)
}

func (t *txConn) QueryRow(query string, args ...any) *sql.Row {
	return t.conn.QueryRowContext(t.ctx, query, args...)
}

func (t *txConn) Commit() error {
	if _, err := t.conn.ExecContext(t.ctx, `COMMIT`); err != nil {
		_, _ = t.conn.ExecContext(t.ctx, `ROLLBACK`)
		t.conn.Close()
		return err
	}
	return t.conn.Close()
}

func (t *txConn) Rollback() error {
	_, err := t.conn.ExecContext(t.ctx, `ROLLBACK`)
	if cerr := t.conn.Close(); err == nil {
		err = cerr
	}
	return err
}

// tableColumns 返回表的列名集合；表不存在时返回空集合。
// PRAGMA 的参数不能用占位符，这里的表名都是包内常量，不接受外部输入。
func tableColumns(q queryer, table string) (map[string]bool, error) {
	rows, err := q.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

// sessionTables 是会话表的建表语句。用户与群以平台标识(文本)记录。
var sessionTables = map[string]string{
	"sessions": `CREATE TABLE IF NOT EXISTS sessions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			scope TEXT NOT NULL,
			group_id TEXT NOT NULL DEFAULT '',
			user_id TEXT NOT NULL DEFAULT '',
			title TEXT DEFAULT '',
			summary TEXT DEFAULT '',
			mode TEXT NOT NULL DEFAULT '',
			messages TEXT DEFAULT '[]',
			created_at INTEGER DEFAULT 0,
			updated_at INTEGER DEFAULT 0,
			revision INTEGER NOT NULL DEFAULT 0
		)`,
	"session_state": `CREATE TABLE IF NOT EXISTS session_state (
			scope TEXT NOT NULL,
			group_id TEXT NOT NULL DEFAULT '',
			user_id TEXT NOT NULL DEFAULT '',
			current_id INTEGER DEFAULT 0,
			PRIMARY KEY(scope, group_id, user_id)
		)`,
}

func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "session.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开会话数据库: %w", err)
	}
	// B5 实测：放开到 4 条连接对写入路径毫无收益（conc=1/4/8/16 的 p50 与吞吐
	// 完全相同），因为本包所有写与大部分读都在 s.mu 这把普通 Mutex 后面串行，
	// 瓶颈不在连接数；只有不持锁的 List 能吃到并发，纯读微基准因此快约 25%
	// （7.2k→9.3k 次/秒），但该量级远高于真实负载，而代价是 busy_timeout 从
	// 「唯一连接上的设置」退化为「仅一条连接生效」。故保持 1。
	// 数据见 docs/B5-REPORT.md 与 store/schema.EnableWAL 的说明。
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	// WAL + busy_timeout：回滚日志每次提交都要建/删 journal 并多次 fsync，
	// 而这里每次工具调用要做 2~3 次同步提交（BeginStep/UpdateStep），是端到端
	// 延迟的主要来源。详见 store/schema.EnableWAL 的注释。
	if err := schema.EnableWAL(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("设置会话数据库 PRAGMA: %w", err)
	}
	if err := s.migrateLegacy(); err != nil {
		db.Close()
		return nil, err
	}
	for _, table := range []string{"sessions", "session_state"} {
		if _, err := db.Exec(sessionTables[table]); err != nil {
			db.Close()
			return nil, fmt.Errorf("初始化会话表: %w", err)
		}
	}
	// 老数据库以增量迁移补齐上下文版本；所有上下文写入均递增此版本。
	rows, err := db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		db.Close()
		return nil, err
	}
	hasRevision := false
	hasMode := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var def interface{}
		if err := rows.Scan(&cid, &name, &typ, &notnull, &def, &pk); err != nil {
			rows.Close()
			db.Close()
			return nil, err
		}
		hasRevision = hasRevision || name == "revision"
		hasMode = hasMode || name == "mode"
	}
	rows.Close()
	if !hasRevision {
		if _, err := db.Exec(`ALTER TABLE sessions ADD COLUMN revision INTEGER NOT NULL DEFAULT 0`); err != nil {
			db.Close()
			return nil, err
		}
	}
	if !hasMode {
		if _, err := db.Exec(`ALTER TABLE sessions ADD COLUMN mode TEXT NOT NULL DEFAULT ''`); err != nil {
			db.Close()
			return nil, err
		}
	}
	// 旧版以 QQ 号(整数)记录身份; 平台标识为文本, 需要重建表。
	for _, table := range []string{"sessions", "session_state"} {
		outdated, err := schema.NonTextColumns(db, table, "group_id", "user_id")
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("检查会话表 %s: %w", table, err)
		}
		if len(outdated) == 0 {
			continue
		}
		if err := schema.Rebuild(db, table, sessionTables[table]); err != nil {
			db.Close()
			return nil, fmt.Errorf("迁移会话表 %s: %w", table, err)
		}
	}
	// 合并会话与私聊会话用空串表示"没有对应用户或群", 旧表中该值为 0。
	for _, table := range []string{"sessions", "session_state"} {
		if err := schema.BlankZeros(db, table, "group_id", "user_id"); err != nil {
			db.Close()
			return nil, err
		}
	}
	if err := s.initRuns(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// migrateLegacy 将旧版 sessions 表(key/messages/updated_at)迁移到新结构。
//
// 整个迁移必须是一个事务：RENAME → 重建 → 循环复制 → DROP，任何一步中断
// 都要整体回滚，下次启动可以安全重跑。判定条件也不再只认"新表里没有 scope
// 列"：只要 sessions_legacy 还在，就说明上次迁移中断，必须进入恢复流程。
// 这样即使崩溃发生在旧代码（无事务）留下的"新旧两表并存"状态，也能补齐。
func (s *Store) migrateLegacy() error {
	needed, err := s.legacyMigrationNeeded()
	if err != nil {
		return err
	}
	if !needed {
		return nil
	}
	return s.withImmediateTx(func(tx *txConn) error {
		return s.migrateLegacyTx(tx)
	})
}

// legacyMigrationNeeded 只在事务外做结构探测；真正的判定会在事务内重做一次。
func (s *Store) legacyMigrationNeeded() (bool, error) {
	sessionsCols, err := tableColumns(s.db, "sessions")
	if err != nil {
		return false, err
	}
	legacyCols, err := tableColumns(s.db, "sessions_legacy")
	if err != nil {
		return false, err
	}
	// 没有旧结构，也没有中断残留：交给后续 CREATE IF NOT EXISTS。
	if len(legacyCols) == 0 && !sessionsCols["key"] {
		return false, nil
	}
	if sessionsCols["scope"] && len(legacyCols) == 0 {
		return false, nil // 已是新结构
	}
	return true, nil
}

// migrateLegacyTx 在事务内执行迁移，事务体内的一切读写都走 tx。
func (s *Store) migrateLegacyTx(tx *txConn) error {
	sessionsCols, err := tableColumns(tx, "sessions")
	if err != nil {
		return err
	}
	legacyCols, err := tableColumns(tx, "sessions_legacy")
	if err != nil {
		return err
	}
	// 两张旧结构表同时存在无法判断哪份才是最新的，宁可停下也不猜。
	if sessionsCols["key"] && len(legacyCols) > 0 {
		return fmt.Errorf("迁移: sessions 与 sessions_legacy 同时是旧结构, 需人工检查")
	}
	if sessionsCols["key"] {
		if _, err := tx.Exec(`ALTER TABLE sessions RENAME TO sessions_legacy`); err != nil {
			return fmt.Errorf("迁移: 重命名旧表失败: %w", err)
		}
		if legacyCols, err = tableColumns(tx, "sessions_legacy"); err != nil {
			return err
		}
	}
	if len(legacyCols) == 0 {
		return nil
	}

	type legacyRow struct {
		key      string
		messages string
		updated  int64
	}
	var legacy []legacyRow
	rs, err := tx.Query(`SELECT key, messages, updated_at FROM sessions_legacy`)
	if err != nil {
		return fmt.Errorf("迁移: 读取旧数据失败: %w", err)
	}
	for rs.Next() {
		var r legacyRow
		if err := rs.Scan(&r.key, &r.messages, &r.updated); err != nil {
			rs.Close()
			return err
		}
		legacy = append(legacy, r)
	}
	if err := rs.Err(); err != nil {
		rs.Close()
		return err
	}
	rs.Close()

	// 先确保目标表存在；session_state 也必须在这里建好，否则下面的指针写入
	// 会在"只有旧 sessions 表"的库上失败。
	if _, err := tx.Exec(sessionTables["sessions"]); err != nil {
		return fmt.Errorf("迁移: 重建表失败: %w", err)
	}
	if _, err := tx.Exec(sessionTables["session_state"]); err != nil {
		return fmt.Errorf("迁移: 初始化当前会话表失败: %w", err)
	}

	migrated := 0
	for i, r := range legacy {
		scope, gid, uid := parseLegacyKey(r.key)
		now := r.updated
		if now == 0 {
			now = time.Now().Unix()
		}
		// 幂等：上次迁移可能已经复制过这一行（旧代码在循环中途崩溃）。
		var id int64
		err := tx.QueryRow(
			`SELECT id FROM sessions WHERE scope=? AND group_id=? AND user_id=? AND messages=? LIMIT 1`,
			scope, gid, uid, r.messages).Scan(&id)
		switch {
		case err == sql.ErrNoRows:
			res, err := tx.Exec(
				`INSERT INTO sessions(scope, group_id, user_id, title, messages, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
				scope, gid, uid, "", r.messages, now, now)
			if err != nil {
				return fmt.Errorf("迁移: 插入数据失败: %w", err)
			}
			if id, err = res.LastInsertId(); err != nil {
				return fmt.Errorf("迁移: 读取新会话 id 失败: %w", err)
			}
			migrated++
		case err != nil:
			return fmt.Errorf("迁移: 检查已有数据失败: %w", err)
		}
		// 只在没有当前指针时补，避免恢复时覆盖用户后来切换过的会话。
		if _, err := tx.Exec(
			`INSERT INTO session_state(scope, group_id, user_id, current_id) VALUES(?,?,?,?)
			 ON CONFLICT(scope, group_id, user_id) DO NOTHING`,
			scope, gid, uid, id); err != nil {
			return fmt.Errorf("迁移: 写入当前会话失败: %w", err)
		}
		if migrateLegacyTestHook != nil {
			migrateLegacyTestHook(i + 1)
		}
	}

	if _, err := tx.Exec(`DROP TABLE IF EXISTS sessions_legacy`); err != nil {
		return fmt.Errorf("迁移: 删除旧表失败: %w", err)
	}
	if migrated > 0 {
		fmt.Printf("[session] 已迁移 %d 条旧会话记录\n", migrated)
	}
	return nil
}

// parseLegacyKey 解析旧 key: g<group>_u<user> 或 p<user>
func parseLegacyKey(key string) (scope string, groupID, userID string) {
	if strings.HasPrefix(key, "g") {
		// g<group>_u<user>
		rest := strings.TrimPrefix(key, "g")
		if idx := strings.Index(rest, "_u"); idx >= 0 {
			return "group", rest[:idx], rest[idx+2:]
		}
	}
	if strings.HasPrefix(key, "p") {
		return "private", "", strings.TrimPrefix(key, "p")
	}
	return "private", "", ""
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) create(scope string, groupID, userID string, title string) (*Session, error) {
	return s.Create(scope, groupID, userID, title)
}

// GetCurrent 获取当前会话, 不存在则创建。
//
// 读 current_id 与"不存在就创建"必须在同一个 BEGIN IMMEDIATE 事务里：
// mu 只保护进程内，两个进程打开同一个 db 时，双方都可能读到空指针再各建
// 一个会话，后写的覆盖指针，先写的变成孤儿。写锁在事务起点就拿到，第二个
// 进程会等第一个提交，然后看到真实结果。
func (s *Store) GetCurrent(scope string, groupID, userID string, defaultTitle string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out *Session
	err := s.withImmediateTx(func(tx *txConn) error {
		var curID int64
		err := tx.QueryRow(`SELECT current_id FROM session_state WHERE scope=? AND group_id=? AND user_id=?`,
			scope, groupID, userID).Scan(&curID)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil && curID != 0 {
			ses, err := getByID(tx, curID)
			if err != nil {
				return err
			}
			if ses != nil && ses.BelongsTo(scope, groupID, userID) {
				out = ses
				return nil
			}
		}
		ses, err := createInTx(tx, scope, groupID, userID, defaultTitle)
		if err != nil {
			return err
		}
		out = ses
		return nil
	})
	return out, err
}

// Lookup 只读取当前会话；不存在时返回 nil，不创建任何记录。
// 供只读检查（如群级模式判断）使用，避免为不存在的会话产生副作用。
func (s *Store) Lookup(scope string, groupID, userID string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var curID int64
	err := s.db.QueryRow(`SELECT current_id FROM session_state WHERE scope=? AND group_id=? AND user_id=?`,
		scope, groupID, userID).Scan(&curID)
	if err == sql.ErrNoRows || curID == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ses, err := s.getByIDLocked(curID)
	if err != nil || ses == nil || !ses.BelongsTo(scope, groupID, userID) {
		return nil, err
	}
	return ses, nil
}

// Create 新建一个会话并切换为当前
func (s *Store) Create(scope string, groupID, userID string, title string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out *Session
	err := s.withImmediateTx(func(tx *txConn) error {
		var err error
		out, err = createInTx(tx, scope, groupID, userID, title)
		return err
	})
	return out, err
}

// createInTx 在调用方的事务里插入会话并设置当前指针。
// 两条语句必须同一事务：中间崩溃会留下 List 里能看到的孤儿会话；合并后
// WAL 下也只提交一次（一次 fsync）。
func createInTx(tx *txConn, scope string, groupID, userID string, title string) (*Session, error) {
	now := time.Now().Unix()
	res, err := tx.Exec(
		`INSERT INTO sessions(scope, group_id, user_id, title, messages, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
		scope, groupID, userID, title, "[]", now, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO session_state(scope, group_id, user_id, current_id) VALUES(?,?,?,?)`,
		scope, groupID, userID, id); err != nil {
		return nil, err
	}
	return &Session{ID: id, Scope: scope, GroupID: groupID, UserID: userID, Title: title, Messages: []Message{}, CreatedAt: now, UpdatedAt: now}, nil
}

// List 列出该用户的所有会话(不含消息, 仅元数据)
func (s *Store) List(scope string, groupID, userID string) ([]Session, error) {
	rows, err := s.db.Query(
		`SELECT id, scope, group_id, user_id, title, summary, mode, created_at, updated_at FROM sessions
		 WHERE scope=? AND group_id=? AND user_id=? ORDER BY updated_at DESC`,
		scope, groupID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var se Session
		if err := rows.Scan(&se.ID, &se.Scope, &se.GroupID, &se.UserID, &se.Title, &se.Summary, &se.Mode, &se.CreatedAt, &se.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, se)
	}
	return out, rows.Err()
}

// Get 按 ID 获取完整会话(含消息)
func (s *Store) Get(id int64) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getByIDLocked(id)
}

func (s *Store) getByIDLocked(id int64) (*Session, error) {
	return getByID(s.db, id)
}

func getByID(q queryer, id int64) (*Session, error) {
	var se Session
	var raw string
	err := q.QueryRow(
		`SELECT id, scope, group_id, user_id, title, summary, mode, messages, created_at, updated_at, revision FROM sessions WHERE id=?`,
		id).Scan(&se.ID, &se.Scope, &se.GroupID, &se.UserID, &se.Title, &se.Summary, &se.Mode, &raw, &se.CreatedAt, &se.UpdatedAt, &se.Revision)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if err := json.Unmarshal([]byte(raw), &se.Messages); err != nil {
		se.Messages = []Message{}
	}
	return &se, nil
}

// Switch 切换当前会话。归属校验与指针写入必须在同一事务内：
// 校验通过后另一进程可能删掉会话或切走指针，分开写会把旧判断落成新状态
// （lost update）。IMMEDIATE 事务保证校验时持有写锁。
func (s *Store) Switch(scope string, groupID, userID string, id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withImmediateTx(func(tx *txConn) error {
		se, err := getByID(tx, id)
		if err != nil {
			return err
		}
		if se == nil || !se.BelongsTo(scope, groupID, userID) {
			return ErrNotOwned
		}
		_, err = tx.Exec(`INSERT OR REPLACE INTO session_state(scope, group_id, user_id, current_id) VALUES(?,?,?,?)`,
			scope, groupID, userID, id)
		return err
	})
}

// Append 追加消息到指定会话。
//
// 读-改-写走 revision CAS：先读快照，再 `WHERE id=? AND revision=?` 条件写，
// 冲突（RowsAffected=0）说明另一个进程在读取之后追加过，必须重读合并后重试。
// 不能改成"读全量直接写回"——那正是跨进程丢更新的来源。
func (s *Store) Append(id int64, msgs []Message, maxWindow int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	const maxAttempts = 8
	for attempt := 0; attempt < maxAttempts; attempt++ {
		se, err := s.getByIDLocked(id)
		if err != nil {
			return err
		}
		if se == nil {
			return fmt.Errorf("会话不存在: %d", id)
		}
		merged := make([]Message, 0, len(se.Messages)+len(msgs))
		merged = append(merged, se.Messages...)
		merged = append(merged, msgs...)
		if maxWindow > 0 && len(merged) > maxWindow {
			merged = merged[len(merged)-maxWindow:]
		}
		raw, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		res, err := s.db.Exec(`UPDATE sessions SET messages=?, updated_at=?, revision=revision+1 WHERE id=? AND revision=?`,
			string(raw), time.Now().Unix(), id, se.Revision)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			return nil
		}
		// 冲突：另一个进程先提交了。退避后重读，避免双方持续对撞。
		if attempt+1 < maxAttempts {
			time.Sleep(time.Duration(attempt+1) * time.Millisecond)
		}
	}
	return ErrConflict
}

// SetSummary 替换摘要；空串明确表示清除。
func (s *Store) SetSummary(id int64, newSummary string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	se, err := s.getByIDLocked(id)
	if err != nil || se == nil {
		return fmt.Errorf("会话不存在: %w", err)
	}
	_, err = s.db.Exec(`UPDATE sessions SET summary=?, updated_at=?, revision=revision+1 WHERE id=?`,
		newSummary, time.Now().Unix(), id)
	return err
}

// ReplaceMessages 用新消息窗口替换(压缩后只保留最近消息)
func (s *Store) ReplaceMessages(id int64, msgs []Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, _ := json.Marshal(msgs)
	_, err := s.db.Exec(`UPDATE sessions SET messages=?, updated_at=?, revision=revision+1 WHERE id=?`,
		string(raw), time.Now().Unix(), id)
	return err
}

// Rename 设置会话标题
func (s *Store) Rename(id int64, title string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE sessions SET title=?, updated_at=? WHERE id=?`, title, time.Now().Unix(), id)
	return err
}

// SetMode 持久化会话模式(work|code)。重启后由 GetCurrent/Get 读回。
func (s *Store) SetMode(id int64, mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE sessions SET mode=?, updated_at=?, revision=revision+1 WHERE id=?`,
		mode, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotOwned
	}
	return nil
}

// Delete 删除会话
func (s *Store) Delete(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM sessions WHERE id=?`, id)
	return err
}

var ErrNotOwned = errors.New("资源不存在或不属于当前会话")
var ErrConflict = errors.New("会话已变化，请重新读取后重试")

func (se *Session) BelongsTo(scope string, groupID, userID string) bool {
	return se.Scope == scope && se.GroupID == groupID && se.UserID == userID
}

func (s *Store) GetScoped(id int64, scope string, groupID, userID string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	se, err := s.getByIDLocked(id)
	if err != nil {
		return nil, err
	}
	if se == nil || !se.BelongsTo(scope, groupID, userID) {
		return nil, ErrNotOwned
	}
	return se, nil
}

func (s *Store) DeleteScoped(id int64, scope string, groupID, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM sessions WHERE id=? AND scope=? AND group_id=? AND user_id=?`, id, scope, groupID, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotOwned
	}
	return nil
}

// CommitContext 一条 SQL 同时提交摘要与窗口，拒绝覆盖生成摘要期间的新消息。
func (s *Store) CommitContext(snapshot *Session, summary string, msgs []Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if msgs == nil {
		msgs = []Message{}
	}
	raw, err := json.Marshal(msgs)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	res, err := s.db.Exec(`UPDATE sessions SET summary=?, messages=?, updated_at=?, revision=revision+1 WHERE id=? AND revision=?`, summary, string(raw), now, snapshot.ID, snapshot.Revision)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	snapshot.Summary, snapshot.Messages, snapshot.UpdatedAt = summary, append([]Message{}, msgs...), now
	snapshot.Revision++
	return nil
}

func (s *Store) Clear(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE sessions SET summary='', messages='[]', updated_at=?, revision=revision+1 WHERE id=?`, time.Now().Unix(), id)
	return err
}
