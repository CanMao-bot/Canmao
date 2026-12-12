// Package usage stores numeric conversation-model usage without message bodies.
package usage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	"gobot/core"
	"gobot/store/schema"
	_ "modernc.org/sqlite"
)

type Options struct{ MaxRows int64 } // 0 retains all; positive enforces a row cap.
type Store struct {
	db      *sql.DB
	maxRows int64
}

func New(dir string, opts Options) (*Store, error) {
	if opts.MaxRows < 0 {
		return nil, fmt.Errorf("usage max_rows must be nonnegative")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "usage.db"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err = schema.EnableWAL(db); err == nil {
		err = migrate(db, nil)
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize usage: %w", err)
	}
	s := &Store{db: db, maxRows: opts.MaxRows}
	if err = s.Cleanup(context.Background(), opts.MaxRows); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Schema creation, indexes and version become visible in one commit. An
// interrupted migration cannot publish a version with missing tables/indexes.
func migrate(db *sql.DB, after func(int) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version > 2 {
		return fmt.Errorf("unsupported usage schema version %d", version)
	}
	if version == 0 {
		queries := []string{
			`CREATE TABLE IF NOT EXISTS usage_calls (
			 id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, session_id INTEGER NOT NULL,
			 mode TEXT NOT NULL CHECK(mode IN ('work','code')), provider TEXT NOT NULL, model TEXT NOT NULL,
			 category TEXT NOT NULL DEFAULT '',
			 prompt INTEGER NOT NULL DEFAULT -1 CHECK(prompt>=-1), cached INTEGER NOT NULL DEFAULT -1 CHECK(cached>=-1),
			 cache_write INTEGER NOT NULL DEFAULT -1 CHECK(cache_write>=-1), completion INTEGER NOT NULL DEFAULT -1 CHECK(completion>=-1),
			 reasoning INTEGER NOT NULL DEFAULT -1 CHECK(reasoning>=-1), total INTEGER NOT NULL DEFAULT -1 CHECK(total>=-1),
			 raw_shape TEXT NOT NULL, failed INTEGER NOT NULL, error_class TEXT NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS usage_ts_mode ON usage_calls(ts,mode)`,
			`CREATE TABLE IF NOT EXISTS usage_meta (key TEXT PRIMARY KEY, value INTEGER NOT NULL)`,
			`PRAGMA user_version=2`,
		}
		for i, q := range queries {
			if _, err = tx.Exec(q); err != nil {
				return err
			}
			if after != nil {
				if err = after(i); err != nil {
					return err
				}
			}
		}
	} else if version == 1 {
		// B21: 调用类别。旧行保持空串 = 未知类别，绝不默认成 main。
		queries := []string{
			`ALTER TABLE usage_calls ADD COLUMN category TEXT NOT NULL DEFAULT ''`,
			`PRAGMA user_version=2`,
		}
		for i, q := range queries {
			if _, err = tx.Exec(q); err != nil {
				return err
			}
			if after != nil {
				if err = after(i); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

func (s *Store) Insert(e core.ModelUsage) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO usage_calls(ts,session_id,mode,provider,model,category,prompt,cached,cache_write,completion,reasoning,total,raw_shape,failed,error_class) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.TS, e.SessionID, e.Mode, e.Provider, e.Model, e.Category, e.Prompt, e.Cached, e.CacheWrite, e.Completion, e.Reasoning, e.Total, e.RawShape, e.Failed, e.ErrorClass)
	if err != nil {
		return err
	}
	// Persist the first collected timestamp independently of retention cleanup.
	if _, err = tx.Exec(`INSERT OR IGNORE INTO usage_meta(key,value) VALUES('since',?)`, e.TS); err != nil {
		return err
	}
	if err = cleanup(context.Background(), tx, s.maxRows); err != nil {
		return err
	}
	return tx.Commit()
}

func cleanup(ctx context.Context, tx *sql.Tx, maxRows int64) error {
	if maxRows < 0 {
		return fmt.Errorf("usage max_rows must be nonnegative")
	}
	if maxRows == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM usage_calls WHERE id IN (SELECT id FROM usage_calls ORDER BY ts DESC,id DESC LIMIT -1 OFFSET ?)`, maxRows)
	return err
}

// Cleanup is explicit and also applied during Insert when MaxRows is positive.
// It deletes only usage_calls, never sessions or another store's tables.
func (s *Store) Cleanup(ctx context.Context, maxRows int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = cleanup(ctx, tx, maxRows); err != nil {
		return err
	}
	return tx.Commit()
}

type Group string

const (
	ByMode     Group = "mode"
	ByModel    Group = "model"
	ByProvider Group = "provider"
	// ByCategory 按调用类别分桶(main / subagent / aux:<用途>)。
	// 空类别来自 B21 之前的历史行，调用方必须显示为“未知类别”。
	ByCategory Group = "category"
)
const MinimumRateSamples int64 = 2

type Aggregate struct {
	// Mode 是会话模式；Key 是分组键(模型/提供商/调用类别)。
	// ByMode 时 Key 为空串。
	Mode, Key                                                string
	Calls, Failures                                          int64
	Prompt, Cached, CacheWrite, Completion, Reasoning, Total int64
	PromptKnown                                              int64
	RateCalls, RatePrompt, RateCached                        int64
}

// HitRate uses ONLY paired observations (known Cached and Prompt>0, Cached<=Prompt).
// Denominator Prompt includes cache reads AND cache writes, including Anthropic
// cache_creation_input_tokens. Unknown cache fields never enter as zero.
// Two paired calls are the minimum: one explicit zero is still insufficient.
func (a Aggregate) HitRate() (float64, bool) {
	if a.RateCalls < MinimumRateSamples || a.RatePrompt <= 0 {
		return 0, false
	}
	return float64(a.RateCached) / float64(a.RatePrompt), true
}

func (a Aggregate) AveragePrompt() (float64, bool) {
	if a.PromptKnown == 0 {
		return 0, false
	}
	return float64(a.Prompt) / float64(a.PromptKnown), true
}

// EstimatedSavings is additional cached tokens at target, not currency or a
// promise of provider billing savings. Only the paired sample population counts.
func (a Aggregate) EstimatedSavings(target float64) (int64, bool) {
	rate, ok := a.HitRate()
	if !ok || target < 0 || target > 1 {
		return 0, false
	}
	if target <= rate {
		return 0, true
	}
	return int64(target*float64(a.RatePrompt)) - a.RateCached, true
}

// Query aggregates [since,until); no per-session message data is read.
func (s *Store) Query(ctx context.Context, since, until int64, group Group) ([]Aggregate, error) {
	key := "''"
	switch group {
	case ByMode:
	case ByModel:
		key = "model"
	case ByProvider:
		key = "provider"
	case ByCategory:
		key = "category"
	default:
		return nil, fmt.Errorf("unknown usage grouping")
	}
	paired := `prompt>0 AND cached>=0 AND cached<=prompt`
	sum := func(column string) string {
		return `COALESCE(SUM(CASE WHEN ` + column + `>=0 THEN ` + column + ` END),-1)`
	}
	q := `SELECT mode,` + key + `,COUNT(*),SUM(failed),` + sum("prompt") + `,` + sum("cached") + `,` + sum("cache_write") + `,` + sum("completion") + `,` + sum("reasoning") + `,` + sum("total") + `,
	 SUM(CASE WHEN prompt>=0 THEN 1 ELSE 0 END),
	 SUM(CASE WHEN ` + paired + ` THEN 1 ELSE 0 END),
	 SUM(CASE WHEN ` + paired + ` THEN prompt ELSE 0 END),
	 SUM(CASE WHEN ` + paired + ` THEN cached ELSE 0 END)
	 FROM usage_calls WHERE ts>=? AND ts<? GROUP BY mode,` + key + ` ORDER BY mode,COUNT(*) DESC,` + key
	rows, err := s.db.QueryContext(ctx, q, since, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Aggregate
	for rows.Next() {
		var a Aggregate
		if err = rows.Scan(&a.Mode, &a.Key, &a.Calls, &a.Failures, &a.Prompt, &a.Cached, &a.CacheWrite, &a.Completion, &a.Reasoning, &a.Total, &a.PromptKnown, &a.RateCalls, &a.RatePrompt, &a.RateCached); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
