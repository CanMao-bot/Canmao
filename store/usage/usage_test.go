package usage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/schema"
)

func openTestStore(t *testing.T, opts Options) *Store {
	t.Helper()
	s, err := New(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}
func event(ts int64, mode, provider, model string, prompt, cached int64) core.ModelUsage {
	return core.ModelUsage{TS: ts, SessionID: 7, Mode: mode, Provider: provider, Model: model, ModelTokens: core.ModelTokens{Prompt: prompt, Cached: cached, CacheWrite: -1, Completion: -1, Reasoning: -1, Total: -1, RawShape: "openai"}}
}
func insert(t *testing.T, s *Store, e core.ModelUsage) {
	t.Helper()
	if err := s.Insert(e); err != nil {
		t.Fatal(err)
	}
}

// B21: 调用类别独立成桶；空类别来自旧库，必须落进未知桶而不是 main。
func TestUsageCategoryBuckets(t *testing.T) {
	s := openTestStore(t, Options{})
	mainRow := event(100, "work", "p", "m", 1000, 800)
	mainRow.Category = core.UsageCategoryMain
	auxRow := event(101, "work", "p", "m", 190, 0)
	auxRow.Category = core.UsageCategoryAux + "note"
	subRow := event(102, "work", "p", "m", 5000, 4000)
	subRow.Category = core.UsageCategorySubagent
	oldRow := event(103, "work", "p", "m", 100, 0) // 旧库行：Category 为空
	for _, e := range []core.ModelUsage{mainRow, auxRow, subRow, oldRow} {
		insert(t, s, e)
	}
	rows, err := s.Query(context.Background(), 0, 200, ByCategory)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]Aggregate{}
	for _, a := range rows {
		byKey[a.Key] = a
	}
	if byKey[core.UsageCategoryMain].Calls != 1 || byKey["aux:note"].Calls != 1 || byKey[core.UsageCategorySubagent].Calls != 1 {
		t.Fatalf("分桶错误: %+v", byKey)
	}
	if byKey[""].Calls != 1 {
		t.Fatalf("旧行应落在空类别(未知)桶: %+v", byKey)
	}
	// 主桶只含主对话样本，不被辅助调用稀释。
	main := byKey[core.UsageCategoryMain]
	if main.RateCalls != 1 || main.RatePrompt != 1000 || main.RateCached != 800 {
		t.Fatalf("主对话桶被污染: %+v", main)
	}
	// 总计仍可对账。
	total, err := s.Query(context.Background(), 0, 200, ByMode)
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, a := range rows {
		sum += a.Calls
	}
	if len(total) != 1 || total[0].Calls != sum || sum != 4 {
		t.Fatalf("对账失败: total=%+v sum=%d", total, sum)
	}
}

// v1 库升级到 v2：新增 category 列，旧行保持空串(未知类别)。
func TestUsageV1MigrationPreservesRowsAsUnknownCategory(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`CREATE TABLE usage_calls (
		 id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, session_id INTEGER NOT NULL,
		 mode TEXT NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL,
		 prompt INTEGER NOT NULL DEFAULT -1, cached INTEGER NOT NULL DEFAULT -1,
		 cache_write INTEGER NOT NULL DEFAULT -1, completion INTEGER NOT NULL DEFAULT -1,
		 reasoning INTEGER NOT NULL DEFAULT -1, total INTEGER NOT NULL DEFAULT -1,
		 raw_shape TEXT NOT NULL, failed INTEGER NOT NULL, error_class TEXT NOT NULL)`,
		`INSERT INTO usage_calls(ts,session_id,mode,provider,model,prompt,cached,raw_shape,failed,error_class)
		 VALUES(100,1,'work','p','m',500,100,'openai',0,'')`,
		`CREATE TABLE usage_meta (key TEXT PRIMARY KEY, value INTEGER NOT NULL)`,
		`PRAGMA user_version=1`,
	} {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := New(dir, Options{})
	if err != nil {
		t.Fatalf("v1 升级失败: %v", err)
	}
	defer s.Close()
	rows, err := s.Query(context.Background(), 0, 200, ByCategory)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Key != "" || rows[0].Calls != 1 {
		t.Fatalf("旧行应保留为未知类别: %+v", rows)
	}
	newRow := event(101, "work", "p", "m", 100, 50)
	newRow.Category = core.UsageCategoryMain
	insert(t, s, newRow)
	rows, err = s.Query(context.Background(), 0, 200, ByCategory)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]int64{}
	for _, a := range rows {
		keys[a.Key] = a.Calls
	}
	if keys[core.UsageCategoryMain] != 1 || keys[""] != 1 {
		t.Fatalf("新旧类别未分开: %+v", keys)
	}
	var version int
	if err = s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
		t.Fatalf("user_version = %d, %v", version, err)
	}
}

func TestUsagePragmasAndIdempotentMigration(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		s, err := New(dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if s.db.Stats().MaxOpenConnections != 1 {
			t.Fatal("connection pool must have one connection")
		}
		var mode string
		var timeout, version int
		if err = s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if err = s.db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
			t.Fatal(err)
		}
		if err = s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		if mode != "wal" || timeout != schema.BusyTimeoutMS || version != 2 {
			t.Fatalf("%s %d %d", mode, timeout, version)
		}
		if i == 0 {
			insert(t, s, event(100, "work", "p", "m", -1, -1))
			if _, err = s.db.Exec(`CREATE TABLE unrelated (value TEXT); INSERT INTO unrelated VALUES('keep')`); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := s.Query(context.Background(), 0, 200, ByMode)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Calls != 1 || rows[0].Prompt != -1 || rows[0].Cached != -1 || rows[0].Completion != -1 || rows[0].RateCalls != 0 {
			t.Fatalf("%+v", rows)
		}
		var kept string
		if err = s.db.QueryRow(`SELECT value FROM unrelated`).Scan(&kept); err != nil || kept != "keep" {
			t.Fatalf("%q %v", kept, err)
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUsageAggregationWindowsAndPairedDenominator(t *testing.T) {
	s := openTestStore(t, Options{})
	for _, e := range []core.ModelUsage{event(100, "work", "a", "m1", 100, 20), event(101, "work", "a", "m1", 900, 180), event(102, "work", "b", "m2", 500, -1), event(103, "work", "b", "m2", -1, 0), event(104, "code", "b", "m2", 200, 100), event(99, "code", "a", "old", 100, 100), event(110, "code", "a", "future", 100, 100)} {
		insert(t, s, e)
	}
	rows, err := s.Query(context.Background(), 100, 110, ByMode)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("%+v", rows)
	}
	a := rows[1] // ORDER BY mode: code then work
	if a.Mode != "work" || a.Calls != 4 || a.Prompt != 1500 || a.PromptKnown != 3 || a.RateCalls != 2 || a.RatePrompt != 1000 || a.RateCached != 200 {
		t.Fatalf("%+v", a)
	}
	if rate, ok := a.HitRate(); !ok || rate != 0.2 {
		t.Fatalf("rate=%v known=%v", rate, ok)
	}
	if avg, ok := a.AveragePrompt(); !ok || avg != 500 {
		t.Fatalf("avg=%v %v", avg, ok)
	}
	if saved, ok := a.EstimatedSavings(0.8); !ok || saved != 600 {
		t.Fatalf("savings=%v %v", saved, ok)
	}
	for _, g := range []Group{ByModel, ByProvider} {
		got, err := s.Query(context.Background(), 100, 110, g)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 || got[1].Calls != 2 || got[2].Calls != 2 {
			t.Fatalf("%s: %+v", g, got)
		}
	}
	if _, err := s.Query(context.Background(), 0, 200, Group("model;DROP TABLE usage_calls")); err == nil {
		t.Fatal("invalid grouping accepted")
	}
}

func TestUsageInsufficientSamplesAndExplicitZero(t *testing.T) {
	for _, a := range []Aggregate{{}, {Calls: 1, RateCalls: 1, RatePrompt: 100, RateCached: 0}, {Calls: 9, RateCalls: 0}, {RateCalls: 2, RatePrompt: 0}} {
		if _, ok := a.HitRate(); ok {
			t.Fatalf("insufficient sample accepted: %+v", a)
		}
		if _, ok := a.EstimatedSavings(0.8); ok {
			t.Fatal("estimate on insufficient sample")
		}
	}
	if rate, ok := (Aggregate{RateCalls: 2, RatePrompt: 200, RateCached: 0}).HitRate(); !ok || rate != 0 {
		t.Fatalf("two known misses must be measured zero: %v %v", rate, ok)
	}
}

func TestUsageRetentionIsBoundedAndAtomic(t *testing.T) {
	s := openTestStore(t, Options{MaxRows: 2})
	for i := int64(1); i <= 4; i++ {
		insert(t, s, event(i, "work", "p", "m", 100, 0))
	}
	var n, first int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_calls`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT value FROM usage_meta WHERE key='since'`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if n != 2 || first != 1 {
		t.Fatalf("rows=%d since=%d", n, first)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_cleanup BEFORE DELETE ON usage_calls BEGIN SELECT RAISE(ABORT,'simulated disk failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Insert(event(5, "work", "p", "m", 100, 0)); err == nil {
		t.Fatal("cleanup failure swallowed")
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_calls`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("insert not rolled back: %d %v", n, err)
	}
	if _, err := s.db.Exec(`DROP TRIGGER fail_cleanup`); err != nil {
		t.Fatal(err)
	}
	if err := s.Cleanup(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_calls`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("cleanup: %d %v", n, err)
	}
	u := openTestStore(t, Options{})
	for i := int64(1); i <= 4; i++ {
		insert(t, u, event(i, "work", "p", "m", 100, 0))
	}
	if err := u.Cleanup(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if err := u.db.QueryRow(`SELECT COUNT(*) FROM usage_calls`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("default retention: %d %v", n, err)
	}
}

func TestUsageMigrationRollsBackEveryStage(t *testing.T) {
	for stage := 0; stage < 4; stage++ {
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "usage.db"))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		want := errors.New("injected migration failure")
		err = migrate(db, func(i int) error {
			if i == stage {
				return want
			}
			return nil
		})
		if !errors.Is(err, want) {
			t.Fatalf("stage %d: %v", stage, err)
		}
		var version int
		if err = db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 0 {
			t.Fatalf("partial version: %d %v", version, err)
		}
		if err = migrate(db, nil); err != nil {
			t.Fatal(err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// This helper is killed by the parent while SQLite has an uncommitted WAL
// transaction. No os.Exit/panic, no simulated successful shutdown/rollback.
func TestUsageCrashHelper(t *testing.T) {
	dir := os.Getenv("GOBOT_USAGE_CRASH_DIR")
	if dir == "" {
		return
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if err = schema.EnableWAL(db); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("GOBOT_USAGE_CRASH_KIND") == "migration" {
		err = migrate(db, func(stage int) error {
			if stage == 3 {
				if err := os.WriteFile(filepath.Join(dir, "ready"), []byte("ready"), 0600); err != nil {
					return err
				}
				for {
					time.Sleep(time.Second)
				}
			}
			return nil
		})
	} else {
		tx, e := db.Begin()
		if e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(`UPDATE usage_calls SET prompt=9999`); e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(dir, "ready"), []byte("ready"), 0600); e != nil {
			t.Fatal(e)
		}
		for {
			time.Sleep(time.Second)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestUsageCrashRecovery(t *testing.T) {
	for _, kind := range []string{"migration", "write"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			if kind == "write" {
				s, err := New(dir, Options{})
				if err != nil {
					t.Fatal(err)
				}
				insert(t, s, event(1, "work", "p", "m", 100, 50))
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUsageCrashHelper$")
			cmd.Env = append(os.Environ(), "GOBOT_USAGE_CRASH_DIR="+dir, "GOBOT_USAGE_CRASH_KIND="+kind)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					if err := cmd.Process.Kill(); err != nil {
						t.Error(err)
					}
					if err := cmd.Wait(); err == nil {
						t.Error("helper unexpectedly exited successfully")
					}
				}
			}()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("helper did not enter transaction")
				case <-tick.C:
				}
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			var exitErr *exec.ExitError
			if err := cmd.Wait(); !errors.As(err, &exitErr) {
				t.Fatalf("expected killed process: %v", err)
			}
			s, err := New(dir, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			rows, err := s.Query(context.Background(), 0, 2, ByMode)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "migration" && len(rows) != 0 {
				t.Fatalf("uncommitted migration rows: %+v", rows)
			}
			if kind == "write" && (len(rows) != 1 || rows[0].Prompt != 100) {
				t.Fatalf("dirty write recovered: %+v", rows)
			}
			var integrity string
			if err = s.db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || !reflect.DeepEqual(integrity, "ok") {
				t.Fatalf("integrity=%s err=%v", integrity, err)
			}
		})
	}
}
