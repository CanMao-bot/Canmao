package sched

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"gobot/store/schema"
)

// tasksSQL 是定时任务表的建表语句。用户与群以平台标识(文本)记录。
const tasksSQL = `CREATE TABLE IF NOT EXISTS tasks (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	type TEXT NOT NULL,
	content TEXT NOT NULL,
	scope TEXT NOT NULL,
	group_id TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	target_at INTEGER DEFAULT 0,
	interval INTEGER DEFAULT 0,
	enabled INTEGER DEFAULT 1,
	run_count INTEGER DEFAULT 0,
	created_at INTEGER DEFAULT 0
)`

// Task 定时任务
type Task struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`    // once=一次性 / repeat=重复
	Content   string `json:"content"` // 要发送的内容
	Scope     string `json:"scope"`   // group / private
	GroupID   string `json:"group_id"`
	UserID    string `json:"user_id"`
	TargetAt  int64  `json:"target_at"` // 首次触发时间(unix)
	Interval  int64  `json:"interval"`  // repeat 间隔秒
	Enabled   bool   `json:"enabled"`
	RunCount  int    `json:"run_count"`
	CreatedAt int64  `json:"created_at"`
}

type Store struct {
	db *sql.DB
	mu sync.Mutex
}

func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "sched.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开定时数据库: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	// WAL + busy_timeout：回滚日志每次提交都要建/删 journal 并多次 fsync，
	// 是 store 层写延迟的主要来源。详见 store/schema.EnableWAL 的注释。
	if err := schema.EnableWAL(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("设置定时数据库 PRAGMA: %w", err)
	}
	if _, err := db.Exec(tasksSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化定时表: %w", err)
	}
	// 旧版以 QQ 号(整数)记录身份; 平台标识为文本, 需要重建表。
	outdated, err := schema.NonTextColumns(db, "tasks", "group_id", "user_id")
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("检查定时表: %w", err)
	}
	if len(outdated) > 0 {
		if err := schema.Rebuild(db, "tasks", tasksSQL); err != nil {
			db.Close()
			return nil, fmt.Errorf("迁移定时表: %w", err)
		}
	}
	// 不区分具体用户或群的任务用空串表示, 旧表中该值为 0。
	if err := schema.BlankZeros(db, "tasks", "group_id", "user_id"); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Add(t *Task) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(
		`INSERT INTO tasks(type, content, scope, group_id, user_id, target_at, interval, enabled, created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		t.Type, t.Content, t.Scope, t.GroupID, t.UserID, t.TargetAt, t.Interval, boolToInt(t.Enabled), t.CreatedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Due 获取到期的启用任务
func (s *Store) Due(now int64) ([]*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT id, type, content, scope, group_id, user_id, target_at, interval, enabled, run_count, created_at
		 FROM tasks WHERE enabled=1 AND target_at<=?`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// List 列出某用户的所有任务
func (s *Store) List(scope string, groupID, userID string) ([]*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT id, type, content, scope, group_id, user_id, target_at, interval, enabled, run_count, created_at
		 FROM tasks WHERE scope=? AND group_id=? AND user_id=? ORDER BY target_at ASC`, scope, groupID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UpdateTarget 更新下次触发时间(重复任务用)
func (s *Store) UpdateTarget(id, next int64, runCount int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE tasks SET target_at=?, run_count=? WHERE id=?`, next, runCount, id)
	return err
}

// Disable 停用任务
func (s *Store) Disable(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE tasks SET enabled=0 WHERE id=?`, id)
	return err
}

func (s *Store) DisableScoped(id int64, scope string, groupID, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE tasks SET enabled=0 WHERE id=? AND scope=? AND group_id=? AND user_id=?`, id, scope, groupID, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("任务不存在或不属于当前会话")
	}
	return nil
}

// Delete 删除任务
func (s *Store) Delete(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM tasks WHERE id=?`, id)
	return err
}

func scanTask(r interface{ Scan(...interface{}) error }) (*Task, error) {
	var t Task
	var enabled int
	var runCount int
	if err := r.Scan(&t.ID, &t.Type, &t.Content, &t.Scope, &t.GroupID, &t.UserID, &t.TargetAt, &t.Interval, &enabled, &runCount, &t.CreatedAt); err != nil {
		return nil, err
	}
	t.Enabled = enabled == 1
	t.RunCount = runCount
	return &t, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// FormatTime 格式化时间为人类可读
func FormatTime(unix int64) string {
	return time.Unix(unix, 0).Format("2006-01-02 15:04")
}

var _ = json.Marshal
