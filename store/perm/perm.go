package perm

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"

	"gobot/store/schema"
)

const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
	RoleBanned = "banned"
)

type Store struct {
	db *sql.DB
	mu sync.Mutex
}

// 用户与群以平台标识(openid)记录, 均为文本。
var tableSQL = map[string]string{
	"users": `CREATE TABLE IF NOT EXISTS users (
			user_id TEXT PRIMARY KEY,
			role TEXT NOT NULL DEFAULT 'member',
			note TEXT DEFAULT '',
			updated_at INTEGER DEFAULT 0
		)`,
	"groups": `CREATE TABLE IF NOT EXISTS groups (
			group_id TEXT PRIMARY KEY,
			name TEXT DEFAULT '',
			ai_enabled INTEGER DEFAULT 0,
			bot_enabled INTEGER DEFAULT 0,
			updated_at INTEGER DEFAULT 0
		)`,
	"group_members": `CREATE TABLE IF NOT EXISTS group_members (
			group_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			role TEXT NOT NULL DEFAULT 'member',
			PRIMARY KEY (group_id, user_id)
		)`,
	"group_ai_policy": `CREATE TABLE IF NOT EXISTS group_ai_policy(group_id TEXT PRIMARY KEY,enabled_by TEXT NOT NULL DEFAULT '',mention_only INTEGER,reply_probability REAL)`,
	"group_ai_audit":  `CREATE TABLE IF NOT EXISTS group_ai_audit(id INTEGER PRIMARY KEY AUTOINCREMENT,group_id TEXT NOT NULL,actor_id TEXT NOT NULL,detail TEXT NOT NULL,at INTEGER NOT NULL)`,
}

var order = []string{"users", "groups", "group_members", "group_ai_policy", "group_ai_audit"}

func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "perm.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开权限数据库: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	// WAL + busy_timeout：回滚日志每次提交都要建/删 journal 并多次 fsync，
	// 是 store 层写延迟的主要来源。详见 store/schema.EnableWAL 的注释。
	if err := schema.EnableWAL(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("设置权限数据库 PRAGMA: %w", err)
	}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) init() error {
	for _, table := range order {
		if _, err := s.db.Exec(tableSQL[table]); err != nil {
			return fmt.Errorf("初始化权限表: %w", err)
		}
	}
	// 旧版以 QQ 号(整数)记录用户与群; 平台标识为文本, 需要重建这些表。
	for table, columns := range map[string][]string{
		"users":           {"user_id"},
		"groups":          {"group_id"},
		"group_members":   {"group_id", "user_id"},
		"group_ai_policy": {"group_id", "enabled_by"},
		"group_ai_audit":  {"group_id", "actor_id"},
	} {
		outdated, err := schema.NonTextColumns(s.db, table, columns...)
		if err != nil {
			return fmt.Errorf("检查权限表 %s: %w", table, err)
		}
		if len(outdated) == 0 {
			continue
		}
		if err := schema.Rebuild(s.db, table, tableSQL[table]); err != nil {
			return fmt.Errorf("迁移权限表 %s: %w", table, err)
		}
	}
	// 旧表中用 0 表示"尚未授权", 统一为空串。
	return schema.BlankZeros(s.db, "group_ai_policy", "enabled_by")
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) GetUserRole(userID string) (string, error) {
	var role string
	err := s.db.QueryRow(`SELECT role FROM users WHERE user_id=?`, userID).Scan(&role)
	if err == sql.ErrNoRows {
		return RoleMember, nil
	}
	if err != nil {
		return RoleMember, err
	}
	return role, nil
}

func (s *Store) SetUserRole(userID string, role string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO users(user_id, role, updated_at) VALUES(?,?,unixepoch())
		ON CONFLICT(user_id) DO UPDATE SET role=?, updated_at=unixepoch()`,
		userID, role, role)
	return err
}

func (s *Store) GetGroupRole(groupID, userID string) (string, error) {
	var role string
	err := s.db.QueryRow(`SELECT role FROM group_members WHERE group_id=? AND user_id=?`, groupID, userID).Scan(&role)
	if err == sql.ErrNoRows {
		return RoleMember, nil
	}
	if err != nil {
		return RoleMember, err
	}
	return role, nil
}

func (s *Store) SetGroupRole(groupID, userID string, role string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO group_members(group_id, user_id, role) VALUES(?,?,?)
		ON CONFLICT(group_id, user_id) DO UPDATE SET role=?`,
		groupID, userID, role, role)
	return err
}

func (s *Store) GroupEnabled(groupID string) bool {
	g, err := s.GroupAI(groupID)
	return err == nil && g.Enabled
}

func (s *Store) SetGroupBot(groupID string, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := 0
	if on {
		v = 1
	}
	_, err := s.db.Exec(`INSERT INTO groups(group_id, bot_enabled, ai_enabled, updated_at) VALUES(?,?,0,unixepoch())
		ON CONFLICT(group_id) DO UPDATE SET bot_enabled=?, updated_at=unixepoch()`,
		groupID, v, v)
	return err
}

func (s *Store) BotEnabled(groupID string) bool {
	var v int
	err := s.db.QueryRow(`SELECT bot_enabled FROM groups WHERE group_id=?`, groupID).Scan(&v)
	if err == sql.ErrNoRows {
		return false // 默认群关闭
	}
	return err == nil && v != 0
}

// CanUseAI: 判断该用户在该群是否可用 AI
func (s *Store) CanUseAI(groupID, userID string, isMaster bool) (bool, error) {
	if !s.BotEnabled(groupID) || !s.GroupEnabled(groupID) {
		return false, nil
	}
	if isMaster {
		return true, nil
	}
	role, err := s.GetUserRole(userID)
	if err != nil {
		return false, err
	}
	if role == RoleBanned {
		return false, nil
	}
	return true, nil
}

func (s *Store) CanUseBot(groupID, userID string, isMaster bool) (bool, error) {
	if isMaster {
		return true, nil
	}
	if !s.BotEnabled(groupID) {
		return false, nil
	}
	role, err := s.GetUserRole(userID)
	if err != nil {
		return false, err
	}
	return role != RoleBanned, nil
}
