package session

import (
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

// migrateLegacy 将旧版 sessions 表(key/messages/updated_at)迁移到新结构
func (s *Store) migrateLegacy() error {
	rows, err := s.db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		return err
	}
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt interface{}
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		cols[name] = true
	}
	rows.Close()

	// 新结构含 scope 列, 旧结构含 key 列
	if cols["scope"] {
		return nil // 已是新结构
	}
	if !cols["key"] {
		return nil // 无 sessions 表或未知结构, 交由后续 CREATE 处理
	}

	// 备份并读取旧数据
	if _, err := s.db.Exec(`ALTER TABLE sessions RENAME TO sessions_legacy`); err != nil {
		return fmt.Errorf("迁移: 重命名旧表失败: %w", err)
	}

	type legacyRow struct {
		key      string
		messages string
		updated  int64
	}
	var legacy []legacyRow
	rs, err := s.db.Query(`SELECT key, messages, updated_at FROM sessions_legacy`)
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
	rs.Close()

	// 重建新表
	createSQL := `CREATE TABLE IF NOT EXISTS sessions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		scope TEXT NOT NULL,
		group_id INTEGER NOT NULL DEFAULT 0,
		user_id INTEGER NOT NULL DEFAULT 0,
		title TEXT DEFAULT '',
		summary TEXT DEFAULT '',
		messages TEXT DEFAULT '[]',
		created_at INTEGER DEFAULT 0,
		updated_at INTEGER DEFAULT 0
	)`
	if _, err := s.db.Exec(createSQL); err != nil {
		return fmt.Errorf("迁移: 重建表失败: %w", err)
	}

	// 插入旧数据, key 格式: g<group>_u<user> 或 p<user>
	for _, r := range legacy {
		scope, gid, uid := parseLegacyKey(r.key)
		now := r.updated
		if now == 0 {
			now = time.Now().Unix()
		}
		res, err := s.db.Exec(
			`INSERT INTO sessions(scope, group_id, user_id, title, messages, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
			scope, gid, uid, "", r.messages, now, now)
		if err != nil {
			return fmt.Errorf("迁移: 插入数据失败: %w", err)
		}
		id, _ := res.LastInsertId()
		// 记录为当前会话
		_, _ = s.db.Exec(`INSERT OR REPLACE INTO session_state(scope, group_id, user_id, current_id) VALUES(?,?,?,?)`,
			scope, gid, uid, id)
	}

	// 删除旧表
	if _, err := s.db.Exec(`DROP TABLE sessions_legacy`); err != nil {
		return fmt.Errorf("迁移: 删除旧表失败: %w", err)
	}
	fmt.Printf("[session] 已迁移 %d 条旧会话记录\n", len(legacy))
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
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	res, err := s.db.Exec(
		`INSERT INTO sessions(scope, group_id, user_id, title, messages, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
		scope, groupID, userID, title, "[]", now, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	// 设为当前会话
	_, err = s.db.Exec(`INSERT OR REPLACE INTO session_state(scope, group_id, user_id, current_id) VALUES(?,?,?,?)`,
		scope, groupID, userID, id)
	if err != nil {
		return nil, err
	}
	return &Session{ID: id, Scope: scope, GroupID: groupID, UserID: userID, Title: title, Messages: []Message{}, CreatedAt: now, UpdatedAt: now}, nil
}

// GetCurrent 获取当前会话, 不存在则创建
func (s *Store) GetCurrent(scope string, groupID, userID string, defaultTitle string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var curID int64
	err := s.db.QueryRow(`SELECT current_id FROM session_state WHERE scope=? AND group_id=? AND user_id=?`,
		scope, groupID, userID).Scan(&curID)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if err == sql.ErrNoRows || curID == 0 {
		return s.createLocked(scope, groupID, userID, defaultTitle)
	}
	ses, err := s.getByIDLocked(curID)
	if err != nil {
		return nil, err
	}
	if ses == nil || !ses.BelongsTo(scope, groupID, userID) {
		return s.createLocked(scope, groupID, userID, defaultTitle)
	}
	return ses, nil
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
	return s.createLocked(scope, groupID, userID, title)
}

func (s *Store) createLocked(scope string, groupID, userID string, title string) (*Session, error) {
	now := time.Now().Unix()
	res, err := s.db.Exec(
		`INSERT INTO sessions(scope, group_id, user_id, title, messages, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
		scope, groupID, userID, title, "[]", now, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	_, err = s.db.Exec(`INSERT OR REPLACE INTO session_state(scope, group_id, user_id, current_id) VALUES(?,?,?,?)`,
		scope, groupID, userID, id)
	if err != nil {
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
	var se Session
	var raw string
	err := s.db.QueryRow(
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

// Switch 切换当前会话
func (s *Store) Switch(scope string, groupID, userID string, id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	se, err := s.getByIDLocked(id)
	if err != nil {
		return err
	}
	if se == nil || !se.BelongsTo(scope, groupID, userID) {
		return ErrNotOwned
	}
	_, err = s.db.Exec(`INSERT OR REPLACE INTO session_state(scope, group_id, user_id, current_id) VALUES(?,?,?,?)`,
		scope, groupID, userID, id)
	return err
}

// Append 追加消息到指定会话
func (s *Store) Append(id int64, msgs []Message, maxWindow int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	se, err := s.getByIDLocked(id)
	if err != nil || se == nil {
		return fmt.Errorf("会话不存在: %w", err)
	}
	se.Messages = append(se.Messages, msgs...)
	if maxWindow > 0 && len(se.Messages) > maxWindow {
		se.Messages = se.Messages[len(se.Messages)-maxWindow:]
	}
	raw, _ := json.Marshal(se.Messages)
	_, err = s.db.Exec(`UPDATE sessions SET messages=?, updated_at=?, revision=revision+1 WHERE id=?`,
		string(raw), time.Now().Unix(), id)
	return err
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
