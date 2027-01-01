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
	kind TEXT NOT NULL DEFAULT 'message',
	content TEXT NOT NULL,
	scope TEXT NOT NULL,
	group_id TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	session_id INTEGER NOT NULL DEFAULT 0,
	actor_id TEXT NOT NULL DEFAULT '',
	prompt TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	workdir TEXT NOT NULL DEFAULT '',
	task_mode TEXT NOT NULL DEFAULT '',
	agent_mode TEXT NOT NULL DEFAULT '',
	announce INTEGER NOT NULL DEFAULT 0,
	timeout_sec INTEGER NOT NULL DEFAULT 0,
	target_at INTEGER DEFAULT 0,
	interval INTEGER DEFAULT 0,
	enabled INTEGER DEFAULT 1,
	run_count INTEGER DEFAULT 0,
	created_at INTEGER DEFAULT 0
)`

// Task 定时任务
type Task struct {
	ID      int64  `json:"id"`
	Type    string `json:"type"` // once=一次性 / repeat=重复
	Kind    string `json:"kind"` // message=发消息(默认) / agent=触发子代理
	Content string `json:"content"`
	Scope   string `json:"scope"` // group / private
	GroupID string `json:"group_id"`
	UserID  string `json:"user_id"`

	// agent 类型的父会话与发起人。message 类型保持零值，行为不变。
	SessionID  int64  `json:"session_id"`
	ActorID    string `json:"actor_id"`
	Prompt     string `json:"prompt"`     // 子代理提示词预设
	Model      string `json:"model"`      // 子代理模型(仅主人/管理员)
	WorkDir    string `json:"workdir"`    // 子代理工作目录
	TaskMode   string `json:"task_mode"`  // normal / plan / goal
	AgentMode  string `json:"agent_mode"` // general / build
	Announce   bool   `json:"announce"`   // 钩子轮次是否允许向群发言
	TimeoutSec int    `json:"timeout_sec"`

	TargetAt  int64 `json:"target_at"` // 首次触发时间(unix)
	Interval  int64 `json:"interval"`  // repeat 间隔秒
	Enabled   bool  `json:"enabled"`
	RunCount  int   `json:"run_count"`
	CreatedAt int64 `json:"created_at"`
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
	// B19: 旧库补列。每次启动都检查，天然幂等；旧行 kind 默认为 message。
	if err := ensureAgentColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("迁移定时任务动作类型: %w", err)
	}
	return s, nil
}

func ensureAgentColumns(db *sql.DB) error {
	cols := []struct {
		name string
		ddl  string
	}{
		{"kind", `kind TEXT NOT NULL DEFAULT 'message'`},
		{"session_id", `session_id INTEGER NOT NULL DEFAULT 0`},
		{"actor_id", `actor_id TEXT NOT NULL DEFAULT ''`},
		{"prompt", `prompt TEXT NOT NULL DEFAULT ''`},
		{"model", `model TEXT NOT NULL DEFAULT ''`},
		{"workdir", `workdir TEXT NOT NULL DEFAULT ''`},
		{"task_mode", `task_mode TEXT NOT NULL DEFAULT ''`},
		{"agent_mode", `agent_mode TEXT NOT NULL DEFAULT ''`},
		{"announce", `announce INTEGER NOT NULL DEFAULT 0`},
		{"timeout_sec", `timeout_sec INTEGER NOT NULL DEFAULT 0`},
	}
	existing := map[string]bool{}
	rows, err := db.Query(`PRAGMA table_info(tasks)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&id, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, c := range cols {
		if existing[c.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE tasks ADD COLUMN ` + c.ddl); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Add(t *Task) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.Kind == "" {
		t.Kind = "message"
	}
	res, err := s.db.Exec(
		`INSERT INTO tasks(type, kind, content, scope, group_id, user_id, session_id, actor_id, prompt, model, workdir, task_mode, agent_mode, announce, timeout_sec, target_at, interval, enabled, created_at)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.Type, t.Kind, t.Content, t.Scope, t.GroupID, t.UserID, t.SessionID, t.ActorID,
		t.Prompt, t.Model, t.WorkDir, t.TaskMode, t.AgentMode, boolToInt(t.Announce), t.TimeoutSec,
		t.TargetAt, t.Interval, boolToInt(t.Enabled), t.CreatedAt)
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
		`SELECT `+taskColumns+` FROM tasks WHERE enabled=1 AND target_at<=?`, now)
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
		`SELECT `+taskColumns+` FROM tasks WHERE scope=? AND group_id=? AND user_id=? ORDER BY target_at ASC`, scope, groupID, userID)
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

const taskColumns = `id, type, kind, content, scope, group_id, user_id, session_id, actor_id,
	prompt, model, workdir, task_mode, agent_mode, announce, timeout_sec,
	target_at, interval, enabled, run_count, created_at`

func scanTask(r interface{ Scan(...interface{}) error }) (*Task, error) {
	var t Task
	var enabled, announce int
	var runCount int
	if err := r.Scan(&t.ID, &t.Type, &t.Kind, &t.Content, &t.Scope, &t.GroupID, &t.UserID,
		&t.SessionID, &t.ActorID, &t.Prompt, &t.Model, &t.WorkDir, &t.TaskMode, &t.AgentMode,
		&announce, &t.TimeoutSec, &t.TargetAt, &t.Interval, &enabled, &runCount, &t.CreatedAt); err != nil {
		return nil, err
	}
	if t.Kind == "" {
		t.Kind = "message"
	}
	t.Enabled = enabled == 1
	t.Announce = announce == 1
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
