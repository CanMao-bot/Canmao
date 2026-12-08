package allow

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"gobot/store/schema"
)

// Entry 一条永久信任记录
type Entry struct {
	ID         int64
	Scope      string // "group" / "private"
	GroupID    string
	UserID     string
	ToolName   string
	CreatedAt  int64
	ApprovedBy string
	Risk       int
}

const allowlistSQL = `CREATE TABLE IF NOT EXISTS allowlist_v2 (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		scope TEXT NOT NULL,
		group_id TEXT NOT NULL DEFAULT '',
		user_id TEXT NOT NULL DEFAULT '',
		tool_name TEXT NOT NULL,
		created_at INTEGER DEFAULT 0,
		approved_by TEXT NOT NULL DEFAULT '',
		risk INTEGER NOT NULL DEFAULT 0,
		UNIQUE(scope, group_id, user_id, tool_name)
	)`

// Store 管理"以后都允许"的免审批记录
type Store struct {
	db *sql.DB
	mu sync.Mutex
}

func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "allow.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开 allow 数据库: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	// WAL + busy_timeout：回滚日志每次提交都要建/删 journal 并多次 fsync，
	// 是 store 层写延迟的主要来源。详见 store/schema.EnableWAL 的注释。
	if err := schema.EnableWAL(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("设置 allow 数据库 PRAGMA: %w", err)
	}
	// v2 不沿用旧版可能由发起人自行授予的高风险权限。
	if _, err := db.Exec(allowlistSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化 allowlist 表: %w", err)
	}
	if outdated, err := schema.NonTextColumns(s.db, "allowlist_v2", "group_id", "user_id", "approved_by"); err != nil {
		return nil, fmt.Errorf("检查 allowlist 表: %w", err)
	} else if len(outdated) > 0 {
		// 旧版以 QQ 号(整数)记录身份; 平台标识为文本, 需要重建表。
		if err := schema.Rebuild(s.db, "allowlist_v2", allowlistSQL); err != nil {
			return nil, fmt.Errorf("迁移 allowlist 表: %w", err)
		}
	}
	// 私聊记录没有群, 旧表中该值为 0; 统一为空串。
	if err := schema.BlankZeros(s.db, "allowlist_v2", "group_id", "user_id", "approved_by"); err != nil {
		return nil, fmt.Errorf("迁移 allowlist 表的空标识: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// IsAllowed 检查该作用域下某工具是否已被永久允许
func (s *Store) IsAllowed(scope string, groupID, userID string, toolName string) bool {
	var id int64
	err := s.db.QueryRow(
		`SELECT id FROM allowlist_v2 WHERE scope=? AND group_id=? AND user_id=? AND tool_name=?`,
		scope, groupID, userID, toolName).Scan(&id)
	return err == nil
}

// Add 记录永久允许
func (s *Store) Add(scope string, groupID, userID string, toolName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT OR IGNORE INTO allowlist_v2(scope, group_id, user_id, tool_name, created_at) VALUES(?,?,?,?,?)`,
		scope, groupID, userID, toolName, time.Now().Unix())
	return err
}

// Revoke 移除永久允许
func (s *Store) Revoke(scope string, groupID, userID string, toolName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`DELETE FROM allowlist_v2 WHERE scope=? AND group_id=? AND user_id=? AND tool_name=?`,
		scope, groupID, userID, toolName)
	return err
}

// ListByTool 列出某工具名下的所有信任记录
func (s *Store) ListByTool(toolName string) ([]Entry, error) {
	rows, err := s.db.Query(`SELECT id, scope, group_id, user_id, tool_name, created_at FROM allowlist_v2 WHERE tool_name=?`, toolName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Scope, &e.GroupID, &e.UserID, &e.ToolName, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// AllList 列出某作用域下该用户的所有信任记录
func (s *Store) AllList(scope string, groupID, userID string) ([]Entry, error) {
	rows, err := s.db.Query(
		`SELECT id, scope, group_id, user_id, tool_name, created_at FROM allowlist_v2 WHERE scope=? AND group_id=? AND user_id=?`,
		scope, groupID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Scope, &e.GroupID, &e.UserID, &e.ToolName, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) Grant(scope string, groupID, userID string, name string, approvedBy string, risk int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO allowlist_v2(scope,group_id,user_id,tool_name,created_at,approved_by,risk) VALUES(?,?,?,?,?,?,?) ON CONFLICT(scope,group_id,user_id,tool_name) DO UPDATE SET approved_by=excluded.approved_by,risk=excluded.risk,created_at=excluded.created_at`, scope, groupID, userID, name, time.Now().Unix(), approvedBy, risk)
	return err
}

func (s *Store) Lookup(scope string, groupID, userID string, name string) (*Entry, error) {
	var e Entry
	err := s.db.QueryRow(`SELECT id,scope,group_id,user_id,tool_name,created_at,approved_by,risk FROM allowlist_v2 WHERE scope=? AND group_id=? AND user_id=? AND tool_name=?`, scope, groupID, userID, name).Scan(&e.ID, &e.Scope, &e.GroupID, &e.UserID, &e.ToolName, &e.CreatedAt, &e.ApprovedBy, &e.Risk)
	return &e, err
}
