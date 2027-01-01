package session

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 本文件是 B5「store 层并发瓶颈」的测量装置，只做测量，不改变产品行为。
//
// 测量目标是把三类原因分开：
//   (a) 单连接造成的人为串行：连接池等待（db.Stats().WaitCount/WaitDuration）
//       与「连接数 1 vs N」在同并发下的吞吐差；
//   (b) 写提交的 fsync 固有延迟：同一工作负载在 synchronous=FULL 与 OFF 下的差；
//   (c) mu 锁竞争：Store 与「同样的 SQL、但没有 mu、连接数 1」的原始实现对比，
//       若两者吞吐一致，说明 mu 并未在单连接之上再叠加串行成本。
//
// 所有对比都用同一份 SQL、同一个进程、同一块磁盘，逐项只改一个变量。

// latencies 汇总一组单次操作耗时，用于报告 P50/P95/P99。
type latencies struct {
	mu   sync.Mutex
	data []time.Duration
}

func (l *latencies) add(d time.Duration) {
	l.mu.Lock()
	l.data = append(l.data, d)
	l.mu.Unlock()
}

func (l *latencies) merge(other []time.Duration) {
	l.mu.Lock()
	l.data = append(l.data, other...)
	l.mu.Unlock()
}

func (l *latencies) percentile(q float64) time.Duration {
	if len(l.data) == 0 {
		return 0
	}
	sorted := make([]time.Duration, len(l.data))
	copy(sorted, l.data)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted[int(q*float64(len(sorted)-1))]
}

// report 把吞吐与分位数写进 bench 结果，便于前后对比。
func (l *latencies) report(b *testing.B, ops int, elapsed time.Duration, extra map[string]float64) {
	b.Helper()
	secs := elapsed.Seconds()
	if secs <= 0 {
		return
	}
	b.ReportMetric(float64(ops)/secs, "steps/s")
	b.ReportMetric(float64(l.percentile(0.5).Microseconds())/1000, "p50_ms")
	b.ReportMetric(float64(l.percentile(0.95).Microseconds())/1000, "p95_ms")
	b.ReportMetric(float64(l.percentile(0.99).Microseconds())/1000, "p99_ms")
	b.ReportMetric(float64(l.percentile(1).Microseconds())/1000, "max_ms")
	for k, v := range extra {
		b.ReportMetric(v, k)
	}
}

// newBenchStore 建一个基准用 store，并给每个并发工作者一个独立会话与任务，
// 贴近真实场景（并发的是不同会话，而不是同一任务）。
func newBenchStore(tb testing.TB, workers int) (*Store, []int64) {
	tb.Helper()
	s, err := New(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { s.Close() })
	runs := make([]int64, workers)
	for w := range runs {
		ses, err := s.Create("private", "", fmt.Sprintf("bench-user-%d", w), "")
		if err != nil {
			tb.Fatal(err)
		}
		run, _, err := s.BeginRun(ses.ID, "", "bench")
		if err != nil {
			tb.Fatal(err)
		}
		runs[w] = run.ID
	}
	return s, runs
}

// storeStepRun 让 conc 个工作者各做 iters 次「登记开始 → 假工作 → 登记结束」。
func storeStepRun(s *Store, runs []int64, conc, iters int, lat *latencies) (int, error) {
	var wg sync.WaitGroup
	var failures int64
	var firstErrMu sync.Mutex
	var firstErr string
	fail := func(err error) {
		atomic.AddInt64(&failures, 1)
		firstErrMu.Lock()
		if firstErr == "" {
			firstErr = err.Error()
		}
		firstErrMu.Unlock()
	}
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, iters)
			for i := 0; i < iters; i++ {
				started := time.Now()
				step, _, err := s.BeginStep(runs[w], fmt.Sprintf("bench-%d-%d-%d", time.Now().UnixNano(), w, i), "bench", "{}")
				if err != nil {
					fail(err)
					continue
				}
				if err := s.UpdateStep(step.ID, "succeeded", "ok"); err != nil {
					fail(err)
				}
				local = append(local, time.Since(started))
			}
			lat.merge(local)
		}(w)
	}
	wg.Wait()
	if firstErr != "" {
		return int(failures), fmt.Errorf("%s", firstErr)
	}
	return int(failures), nil
}

// BenchmarkBeginUpdateStep 覆盖任务书要求的基准①：
// N 个 goroutine 并发「BeginStep → 假工作 → UpdateStep」。
func BenchmarkBeginUpdateStep(b *testing.B) {
	for _, conc := range []int{1, 4, 8, 16} {
		b.Run(fmt.Sprintf("conc=%d", conc), func(b *testing.B) {
			s, runs := newBenchStore(b, conc)
			lat := &latencies{}
			b.ResetTimer()
			started := time.Now()
			failures, err := storeStepRun(s, runs, conc, b.N/conc+1, lat)
			elapsed := time.Since(started)
			b.StopTimer()
			if err != nil {
				b.Fatalf("失败 %d 次: %v", failures, err)
			}
			stats := s.db.Stats()
			lat.report(b, len(lat.data), elapsed, map[string]float64{
				"pool_waits":    float64(stats.WaitCount),
				"pool_wait_ms":  float64(stats.WaitDuration.Milliseconds()),
				"failures":      float64(failures),
				"max_open_conn": float64(stats.MaxOpenConnections),
			})
		})
	}
}

// BenchmarkStepWriteThroughput 覆盖基准②：固定并发下的每秒步骤登记数。
// 每轮固定 8 并发 × 5 次 = 40 次登记，b.N 是轮数；跨版本比较绝对吞吐时看 steps/s。
func BenchmarkStepWriteThroughput(b *testing.B) {
	const conc = 8
	const iters = 5
	b.Run("conc=8", func(b *testing.B) {
		s, runs := newBenchStore(b, conc)
		b.ResetTimer()
		total := 0
		started := time.Now()
		for i := 0; i < b.N; i++ {
			lat := &latencies{}
			failures, err := storeStepRun(s, runs, conc, iters, lat)
			if err != nil {
				b.Fatalf("失败 %d 次: %v", failures, err)
			}
			total += len(lat.data)
		}
		elapsed := time.Since(started)
		b.StopTimer()
		stats := s.db.Stats()
		b.ReportMetric(float64(total)/elapsed.Seconds(), "steps/s")
		b.ReportMetric(float64(stats.WaitCount), "pool_waits")
		b.ReportMetric(float64(stats.WaitDuration.Milliseconds()), "pool_wait_ms")
	})
}

// BenchmarkConcurrentSessionsRead 覆盖基准③：并发读会话历史，测读是否被写挡住。
// 两组：只有读者（底层池是否够用）、读者 + 一个持续写入者（写是否阻塞读）。
func BenchmarkConcurrentSessionsRead(b *testing.B) {
	const sessions = 24
	const messages = 30
	for _, conc := range []int{1, 8, 16} {
		for _, withWriter := range []bool{false, true} {
			name := fmt.Sprintf("conc=%d", conc)
			if withWriter {
				name += "/writer=1"
			}
			b.Run(name, func(b *testing.B) {
				s, _ := newBenchStore(b, 1)
				ids := make([]int64, sessions)
				for i := range ids {
					ses, err := s.Create("private", "", fmt.Sprintf("read-user-%d", i), "")
					if err != nil {
						b.Fatal(err)
					}
					ids[i] = ses.ID
					msgs := make([]Message, messages)
					for m := range msgs {
						msgs[m] = Message{Role: "user", Content: fmt.Sprintf("message-%d", m), Time: time.Now().Unix()}
					}
					if err := s.Append(ses.ID, msgs, 0); err != nil {
						b.Fatal(err)
					}
				}
				stop := make(chan struct{})
				var writerDone sync.WaitGroup
				if withWriter {
					writerDone.Add(1)
					go func() {
						defer writerDone.Done()
						for {
							select {
							case <-stop:
								return
							default:
							}
							if err := s.Append(ids[0], []Message{{Role: "assistant", Content: "write", Time: time.Now().Unix()}}, 400); err != nil {
								return
							}
						}
					}()
				}
				lat := &latencies{}
				b.ResetTimer()
				started := time.Now()
				var wg sync.WaitGroup
				iters := b.N/conc + 1
				for w := 0; w < conc; w++ {
					wg.Add(1)
					go func(w int) {
						defer wg.Done()
						local := make([]time.Duration, 0, iters)
						for i := 0; i < iters; i++ {
							id := ids[(w+i)%len(ids)]
							t0 := time.Now()
							if _, err := s.Get(id); err != nil {
								b.Error(err)
								return
							}
							if _, err := s.List("private", "", fmt.Sprintf("read-user-%d", (w+i)%sessions)); err != nil {
								b.Error(err)
								return
							}
							local = append(local, time.Since(t0))
						}
						lat.merge(local)
					}(w)
				}
				wg.Wait()
				elapsed := time.Since(started)
				b.StopTimer()
				close(stop)
				writerDone.Wait()
				stats := s.db.Stats()
				lat.report(b, len(lat.data), elapsed, map[string]float64{
					"pool_waits":   float64(stats.WaitCount),
					"pool_wait_ms": float64(stats.WaitDuration.Milliseconds()),
				})
			})
		}
	}
}

// ---- 归因用原始实现：同样的 SQL，但可以逐项改连接数 / 日志模式 / 同步级别 ----

const rawStepSchema = `CREATE TABLE IF NOT EXISTS agent_steps (id INTEGER PRIMARY KEY AUTOINCREMENT, run_id INTEGER NOT NULL, call_id TEXT NOT NULL, name TEXT NOT NULL, args TEXT NOT NULL, status TEXT NOT NULL, result TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL, UNIQUE(run_id, call_id))`

// openRawDB 用 DSN 打开一个原始库。PRAGMA 走 DSN 而不是 Exec：
// journal_mode 是文件级持久设置，但 synchronous / busy_timeout 是**每连接**的，
// 用 db.Exec 只作用在当时借到的那条连接上，连接池放大后其余连接会退回默认值。
func openRawDB(tb testing.TB, dir, params string, conns int) *sql.DB {
	tb.Helper()
	dsn := filepath.Join(dir, "raw.db")
	if params != "" {
		dsn = "file:" + filepath.ToSlash(dsn) + "?" + params
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		tb.Fatal(err)
	}
	db.SetMaxOpenConns(conns)
	tb.Cleanup(func() { db.Close() })
	if _, err := db.Exec(rawStepSchema); err != nil {
		tb.Fatal(err)
	}
	return db
}

func rawStepRun(db *sql.DB, conc, iters int, lat *latencies, failures *int64) {
	var wg sync.WaitGroup
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, iters)
			for i := 0; i < iters; i++ {
				started := time.Now()
				res, err := db.Exec(`INSERT INTO agent_steps(run_id,call_id,name,args,status,updated_at) VALUES(?,?,?,?,'pending',?)`,
					int64(w+1), fmt.Sprintf("raw-%d-%d-%d", time.Now().UnixNano(), w, i), "bench", "{}", time.Now().Unix())
				if err == nil {
					var id int64
					if id, err = res.LastInsertId(); err == nil {
						_, err = db.Exec(`UPDATE agent_steps SET status='succeeded',result='ok',updated_at=? WHERE id=?`, time.Now().Unix(), id)
					}
				}
				if err != nil {
					atomic.AddInt64(failures, 1)
					continue
				}
				local = append(local, time.Since(started))
			}
			lat.merge(local)
		}(w)
	}
	wg.Wait()
}

// BenchmarkWritePathAttribution 是 B5 的归因基准：把 (a)(b) 两类原因各自量化。
//   - conc=1 的 p50 是「一次提交的真实服务时间」，只含 fsync/CPU，不含排队；
//     同一日志模式下 synchronous=FULL 与 OFF 的差 → (b) fsync 的代价
//   - conc=8 的吞吐反映排队：同一日志模式下 conns=1 与 conns=4 的差 → (a) 单连接
//     人为串行的代价；WAL 与回滚日志的差 → 日志模式本身能省掉多少同步提交
func BenchmarkWritePathAttribution(b *testing.B) {
	cases := []struct {
		name   string
		params string
		conns  int
	}{
		{"rollback/full/conns=1", "", 1},
		{"rollback/full/conns=4", "_pragma=busy_timeout(5000)", 4},
		{"rollback/off/conns=1", "_pragma=synchronous(off)", 1},
		{"wal/full/conns=1", "_pragma=journal_mode(wal)&_pragma=synchronous(full)", 1},
		{"wal/full/conns=4", "_pragma=journal_mode(wal)&_pragma=synchronous(full)&_pragma=busy_timeout(5000)", 4},
		{"wal/off/conns=4", "_pragma=journal_mode(wal)&_pragma=synchronous(off)&_pragma=busy_timeout(5000)", 4},
	}
	for _, c := range cases {
		for _, conc := range []int{1, 8} {
			b.Run(fmt.Sprintf("%s/conc=%d", c.name, conc), func(b *testing.B) {
				db := openRawDB(b, b.TempDir(), c.params, c.conns)
				lat := &latencies{}
				var failures int64
				b.ResetTimer()
				started := time.Now()
				rawStepRun(db, conc, b.N/conc+1, lat, &failures)
				elapsed := time.Since(started)
				b.StopTimer()
				stats := db.Stats()
				lat.report(b, len(lat.data), elapsed, map[string]float64{
					"pool_waits":   float64(stats.WaitCount),
					"pool_wait_ms": float64(stats.WaitDuration.Milliseconds()),
					"failures":     float64(failures),
				})
			})
		}
	}
}
