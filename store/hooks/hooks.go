// Package hooks persists completion-hook events.
//
// The hook event is the durable outbox between a background task finishing and
// the parent conversation running one extra turn. Deduplication is a UNIQUE
// column in SQLite, not an in-memory map: a restart or a duplicate delivery
// must still see the same (task_id, event) as already accepted.
package hooks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"gobot/store/schema"
)

const table = "hook_events"

const createSQL = `CREATE TABLE IF NOT EXISTS hook_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	parent_session INTEGER NOT NULL,
	scope TEXT NOT NULL,
	group_id TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	actor_id TEXT NOT NULL DEFAULT '',
	task_id TEXT NOT NULL,
	event TEXT NOT NULL,
	announce INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	fired_at INTEGER NOT NULL DEFAULT 0,
	attempts INTEGER NOT NULL DEFAULT 0,
	payload_ref TEXT NOT NULL DEFAULT '',
	payload TEXT NOT NULL DEFAULT '',
	dedup_key TEXT NOT NULL UNIQUE,
	batch_id TEXT NOT NULL DEFAULT '',
	next_at INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL DEFAULT 0
)`

// Status is the durable lifecycle of a hook event.
type Status string

// EventToolBackground 是“后台工具完成”这一类事件的名字。它和子代理的
// finished/failed 共用一张 outbox 与同一套合并/限额，但归类不同：
// 这一批事件只跑一轮时要记在 aux:bgtool 桶里。
const EventToolBackground = "tool_background"

const (
	// StatusWaiting is registered before the background task finishes.
	// Restart compensation keeps it while it is fresh; stale rows are dropped.
	StatusWaiting Status = "waiting"
	// StatusPending is ready to be merged into a parent turn.
	StatusPending Status = "pending"
	// StatusFiring has been claimed by a worker. A crash leaves it here; the
	// startup recovery pass puts it back to pending until attempts run out.
	StatusFiring Status = "firing"
	// StatusFired means the batch was accepted by the parent turn.
	StatusFired Status = "fired"
	// StatusDropped means the event was deliberately discarded (parent gone,
	// group gone, stale, rate limited, queue full). Never retried.
	StatusDropped Status = "dropped"
	// StatusFailed means retries were exhausted.
	StatusFailed Status = "failed"
)

// Event is one hook outbox row.
type Event struct {
	ID            int64
	ParentSession int64
	Scope         string
	GroupID       string
	UserID        string
	ActorID       string
	TaskID        string
	Event         string // finished / failed / cancelled
	Announce      bool
	Status        Status
	CreatedAt     int64
	FiredAt       int64
	Attempts      int
	PayloadRef    string
	Payload       string
	DedupKey      string
	BatchID       string
	NextAt        int64
	LastError     string
}

// Options controls retention. MaxRows=0 keeps every row.
type Options struct {
	MaxRows int64
}

// ErrQueueFull is returned when the pending queue is at its hard cap. The row
// is still written with status=dropped so the drop is visible and countable.
var ErrQueueFull = errors.New("钩子待处理队列已满")

// Store is the SQLite outbox. All methods serialize on one connection.
type Store struct {
	db      *sql.DB
	maxRows int64
	mu      sync.Mutex
	now     func() time.Time
	seq     int64
}

// New opens (and migrates) the hook database.
func New(dir string, opts Options) (*Store, error) {
	if opts.MaxRows < 0 {
		return nil, fmt.Errorf("hooks max_rows must be nonnegative")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "hooks.db"))
	if err != nil {
		return nil, fmt.Errorf("打开钩子数据库: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err = schema.EnableWAL(db); err == nil {
		err = migrate(db)
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化钩子表: %w", err)
	}
	s := &Store{db: db, maxRows: opts.MaxRows, now: time.Now}
	if err = s.Cleanup(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func migrate(db *sql.DB) error {
	for _, q := range []string{
		createSQL,
		`CREATE INDEX IF NOT EXISTS hook_status_created ON hook_events(status, created_at)`,
		`CREATE INDEX IF NOT EXISTS hook_parent_status ON hook_events(parent_session, status)`,
		`CREATE INDEX IF NOT EXISTS hook_dedup ON hook_events(dedup_key)`,
		`PRAGMA user_version=1`,
	} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// Insert persists one hook row. inserted=false means the dedup key already
// existed. When the active queue is full the row is stored as dropped and
// ErrQueueFull is returned with its id.
func (s *Store) Insert(e Event, queueLimit int) (id int64, inserted bool, err error) {
	if e.ParentSession <= 0 {
		return 0, false, fmt.Errorf("钩子缺少父会话")
	}
	if e.TaskID == "" || e.Event == "" {
		return 0, false, fmt.Errorf("钩子缺少 task_id 或事件类型")
	}
	if e.Scope != "group" && e.Scope != "private" {
		return 0, false, fmt.Errorf("未知的钩子作用域: %s", e.Scope)
	}
	if e.DedupKey == "" {
		e.DedupKey = e.TaskID + "\x00" + e.Event
	}
	if e.CreatedAt == 0 {
		e.CreatedAt = s.now().Unix()
	}
	if e.Status == "" {
		e.Status = StatusPending
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	if queueLimit > 0 {
		var active int
		if err = tx.QueryRow(`SELECT count(*) FROM hook_events WHERE status IN (?,?,?)`,
			StatusWaiting, StatusPending, StatusFiring).Scan(&active); err != nil {
			return 0, false, err
		}
		if active >= queueLimit {
			e.Status = StatusDropped
			e.LastError = "queue_full"
			res, insErr := tx.Exec(`INSERT OR IGNORE INTO hook_events(parent_session,scope,group_id,user_id,actor_id,task_id,event,announce,status,created_at,fired_at,attempts,payload_ref,payload,dedup_key,batch_id,next_at,last_error,updated_at)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				e.ParentSession, e.Scope, e.GroupID, e.UserID, e.ActorID, e.TaskID, e.Event, boolInt(e.Announce),
				e.Status, e.CreatedAt, 0, e.Attempts, e.PayloadRef, e.Payload, e.DedupKey, "", 0, e.LastError, s.now().Unix())
			if insErr != nil {
				return 0, false, insErr
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return 0, false, nil
			}
			id, _ = res.LastInsertId()
			if err = s.cleanupTx(tx); err != nil {
				return 0, false, err
			}
			if err = tx.Commit(); err != nil {
				return 0, false, err
			}
			return id, true, ErrQueueFull
		}
	}

	res, err := tx.Exec(`INSERT OR IGNORE INTO hook_events(parent_session,scope,group_id,user_id,actor_id,task_id,event,announce,status,created_at,fired_at,attempts,payload_ref,payload,dedup_key,batch_id,next_at,last_error,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.ParentSession, e.Scope, e.GroupID, e.UserID, e.ActorID, e.TaskID, e.Event, boolInt(e.Announce),
		e.Status, e.CreatedAt, e.FiredAt, e.Attempts, e.PayloadRef, e.Payload, e.DedupKey, e.BatchID, e.NextAt, e.LastError, s.now().Unix())
	if err != nil {
		return 0, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if n == 0 {
		return 0, false, nil
	}
	id, err = res.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	if err = s.cleanupTx(tx); err != nil {
		return 0, false, err
	}
	if err = tx.Commit(); err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// Batch is one merge-window group claimed for a single parent turn.
type Batch struct {
	ID            string
	ParentSession int64
	Events        []Event
	Attempts      int
	CreatedAt     int64
}

// ClaimBatches atomically moves ready pending rows to firing and returns the
// batches. A retry batch keeps its original batch_id so the parent turn can
// use the same idempotency key after a crash.
func (s *Store) ClaimBatches(cutoff, now int64, maxPerBatch int) ([]Batch, error) {
	if maxPerBatch <= 0 {
		maxPerBatch = 10
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT DISTINCT parent_session FROM hook_events
		WHERE status=? AND ((batch_id<>'' AND next_at<=?) OR (batch_id='' AND created_at<=?))
		ORDER BY parent_session`, StatusPending, now, cutoff)
	if err != nil {
		return nil, err
	}
	var parents []int64
	for rows.Next() {
		var p int64
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		parents = append(parents, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	var out []Batch
	seq := 0
	for _, parent := range parents {
		batchID := ""
		// Resume an existing retry batch first.
		var existing string
		err := tx.QueryRow(`SELECT batch_id FROM hook_events
			WHERE status=? AND parent_session=? AND batch_id<>'' AND next_at<=?
			ORDER BY id LIMIT 1`, StatusPending, parent, now).Scan(&existing)
		if err == nil {
			batchID = existing
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		var events []Event
		if batchID != "" {
			events, err = s.claimRowsTx(tx, `SELECT `+columns+` FROM hook_events
				WHERE status=? AND parent_session=? AND batch_id=? ORDER BY id`,
				StatusPending, parent, batchID)
			if err != nil {
				return nil, err
			}
		} else {
			seq++
			s.seq++
			// now is second-granularity; the store sequence prevents two ticks
			// in the same second from sharing a batch id and overwriting each
			// other's terminal status.
			batchID = fmt.Sprintf("hb-%d-%d-%d", now, s.seq, seq)
			events, err = s.claimRowsTx(tx, `SELECT `+columns+` FROM hook_events
				WHERE status=? AND parent_session=? AND batch_id='' AND created_at<=?
				ORDER BY id LIMIT ?`, StatusPending, parent, cutoff, maxPerBatch)
			if err != nil {
				return nil, err
			}
		}
		if len(events) == 0 {
			continue
		}
		for i := range events {
			res, err := tx.Exec(`UPDATE hook_events SET status=?, batch_id=?, attempts=attempts+1, updated_at=?
				WHERE id=? AND status=?`, StatusFiring, batchID, now, events[i].ID, StatusPending)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return nil, fmt.Errorf("钩子批次声明冲突: id=%d", events[i].ID)
			}
			events[i].Status = StatusFiring
			events[i].BatchID = batchID
			events[i].Attempts++
		}
		out = append(out, Batch{ID: batchID, ParentSession: parent, Events: events})
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

const columns = `id,parent_session,scope,group_id,user_id,actor_id,task_id,event,announce,status,created_at,fired_at,attempts,payload_ref,payload,dedup_key,batch_id,next_at,last_error`

func (s *Store) claimRowsTx(tx *sql.Tx, query string, args ...interface{}) ([]Event, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// FinishBatch writes the final state of a claimed batch.
func (s *Store) FinishBatch(batchID string, status Status, nextAt int64, lastError string) error {
	if batchID == "" {
		return fmt.Errorf("缺少批次标识")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().Unix()
	var err error
	switch status {
	case StatusFired:
		_, err = s.db.Exec(`UPDATE hook_events SET status=?, fired_at=?, updated_at=?, last_error=? WHERE batch_id=?`,
			status, now, now, lastError, batchID)
	case StatusPending:
		_, err = s.db.Exec(`UPDATE hook_events SET status=?, next_at=?, updated_at=?, last_error=? WHERE batch_id=?`,
			status, nextAt, now, lastError, batchID)
	default:
		_, err = s.db.Exec(`UPDATE hook_events SET status=?, updated_at=?, last_error=? WHERE batch_id=?`,
			status, now, lastError, batchID)
	}
	return err
}

// SetStatus changes one row's status without touching its batch.
func (s *Store) SetStatus(id int64, status Status, lastError string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().Unix()
	_, err := s.db.Exec(`UPDATE hook_events SET status=?, last_error=?, updated_at=? WHERE id=?`,
		status, lastError, now, id)
	return err
}

// Recover turns crashed firing rows back into pending rows. Rows that already
// exhausted their attempts become failed so they are not retried forever.
func (s *Store) Recover(maxAttempts int) (reset, failed int64, err error) {
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE hook_events SET status=?, last_error='max_attempts', updated_at=? WHERE status=? AND attempts>=?`,
		StatusFailed, s.now().Unix(), StatusFiring, maxAttempts)
	if err != nil {
		return 0, 0, err
	}
	failed, _ = res.RowsAffected()
	res, err = tx.Exec(`UPDATE hook_events SET status=?, updated_at=? WHERE status=?`,
		StatusPending, s.now().Unix(), StatusFiring)
	if err != nil {
		return 0, 0, err
	}
	reset, _ = res.RowsAffected()
	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}
	return reset, failed, nil
}

// OpenRows returns waiting/pending rows for restart validation, oldest first.
func (s *Store) OpenRows(limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 1000
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+columns+` FROM hook_events
		WHERE status IN (?,?) ORDER BY id LIMIT ?`, StatusWaiting, StatusPending, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// CountFiredSince counts distinct fired batches for one parent since a time.
func (s *Store) CountFiredSince(parent int64, since int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	err := s.db.QueryRow(`SELECT count(DISTINCT batch_id) FROM hook_events
		WHERE parent_session=? AND status=? AND fired_at>=? AND batch_id<>''`,
		parent, StatusFired, since).Scan(&n)
	return n, err
}

// CountFiredGlobalSince counts distinct fired batches across all parents.
func (s *Store) CountFiredGlobalSince(since int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	err := s.db.QueryRow(`SELECT count(DISTINCT batch_id) FROM hook_events
		WHERE status=? AND fired_at>=? AND batch_id<>''`, StatusFired, since).Scan(&n)
	return n, err
}

// Counts returns row counts by status.
func (s *Store) Counts() (map[Status]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT status, count(*) FROM hook_events GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[Status]int64{}
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		out[Status(status)] = n
	}
	return out, rows.Err()
}

// Cleanup enforces the terminal-row retention cap. Active rows are never
// removed by retention; OpenRows/Recover exist to drain or drop them.
func (s *Store) Cleanup(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.cleanupTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) cleanupTx(tx *sql.Tx) error {
	if s.maxRows <= 0 {
		return nil
	}
	_, err := tx.Exec(`DELETE FROM hook_events WHERE status IN (?,?,?) AND id NOT IN (
		SELECT id FROM hook_events ORDER BY id DESC LIMIT ?)`,
		StatusFired, StatusDropped, StatusFailed, s.maxRows)
	return err
}

func scan(r interface{ Scan(...interface{}) error }) (Event, error) {
	var e Event
	var announce int
	err := r.Scan(&e.ID, &e.ParentSession, &e.Scope, &e.GroupID, &e.UserID, &e.ActorID,
		&e.TaskID, &e.Event, &announce, &e.Status, &e.CreatedAt, &e.FiredAt, &e.Attempts,
		&e.PayloadRef, &e.Payload, &e.DedupKey, &e.BatchID, &e.NextAt, &e.LastError)
	e.Announce = announce == 1
	return e, err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
