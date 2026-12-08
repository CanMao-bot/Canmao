// b5stress 是 B5「store 层并发瓶颈」的多进程压力入口。
//
// 只用一个进程测不出磁盘 fsync 的尾延迟：同一时刻大量同步提交会把写队列压满，
// 而单进程用 SetMaxOpenConns(1) 时提交天然是一个接一个的。所以这里按上一轮
// （B4）的方式起 6~8 个进程同时压，每个进程各自一个 data 目录（等于线上多个
// 机器人实例共享一块盘），也可以 -shared 让它们压同一个库（等于同库多实例）。
//
// 用法（父进程模式）：
//
//	go run ./tools/b5stress -procs 6 -rounds 3 -conc 4 -steps 100 -reads 50
//	go run ./tools/b5stress -procs 8 -shared -conc 4 -steps 100
//	go run ./tools/b5stress -procs 6 -engine raw -journal wal -sync full -conns 4
//
// 它只读写自己的临时数据库，不碰 data/ 与 config.yaml。
package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"gobot/store/session"
)

// histogram 用固定桶边界记录耗时，便于跨进程合并后算全局分位数。
type histogram struct {
	counts []int64
}

var bucketEdges = buildEdges()

func buildEdges() []float64 {
	edges := make([]float64, 0, 64)
	v := 0.2 // ms
	for v < 120000 {
		edges = append(edges, v)
		v *= 1.06
	}
	edges = append(edges, math.MaxFloat64)
	return edges
}

func newHistogram() *histogram { return &histogram{counts: make([]int64, len(bucketEdges))} }

func (h *histogram) add(d time.Duration) {
	ms := float64(d.Microseconds()) / 1000
	idx := sort.SearchFloat64s(bucketEdges, ms)
	if idx >= len(h.counts) {
		idx = len(h.counts) - 1
	}
	h.counts[idx]++
}

func (h *histogram) mergeInto(other []int64) {
	for i, c := range h.counts {
		other[i] += c
	}
}

// percentileOf 返回分位数所在桶的上界（毫秒），是保守的近似。
func percentileOf(counts []int64, q float64) float64 {
	if len(counts) == 0 {
		return 0
	}
	var total int64
	for _, c := range counts {
		total += c
	}
	if total == 0 {
		return 0
	}
	target := int64(math.Ceil(q * float64(total)))
	var seen int64
	for i, c := range counts {
		seen += c
		if seen >= target {
			return bucketEdges[i]
		}
	}
	return bucketEdges[len(counts)-1]
}

type result struct {
	Proc        int     `json:"proc"`
	Steps       int     `json:"steps"`
	Failures    int     `json:"failures"`
	Reads       int     `json:"reads"`
	ReadFails   int     `json:"read_fails"`
	ElapsedMs   int64   `json:"elapsed_ms"`
	PoolWaits   int64   `json:"pool_waits"`
	PoolWaitMs  int64   `json:"pool_wait_ms"`
	StepHist    []int64 `json:"step_hist"`
	ReadHist    []int64 `json:"read_hist"`
	Journal     string  `json:"journal"`
	Synchronous string  `json:"synchronous"`
	Error       string  `json:"error,omitempty"`
}

type backend struct {
	step   func(callID string) error
	read   func() error
	stats  func() (int64, int64)
	probes func() (journal, synchronous string)
	close  func()
}

func sqlOpen(dsn string, conns int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(conns)
	return db, nil
}

type rawOptions struct {
	engine  string
	journal string
	sync    string
	conns   int
}

func openStoreBackend(dir string, conc int, raw rawOptions) (*backend, error) {
	if raw.engine == "raw" {
		return openRawBackend(dir, conc, raw)
	}
	st, err := session.New(dir)
	if err != nil {
		return nil, err
	}
	runs := make([]int64, conc)
	ids := make([]int64, conc)
	for i := 0; i < conc; i++ {
		se, err := st.Create("private", "", fmt.Sprintf("stress-%d", i), "")
		if err != nil {
			st.Close()
			return nil, err
		}
		ids[i] = se.ID
		run, _, err := st.BeginRun(se.ID, "", "stress")
		if err != nil {
			st.Close()
			return nil, err
		}
		runs[i] = run.ID
	}
	var rr int
	var mu sync.Mutex
	b := &backend{close: func() { st.Close() }}
	b.step = func(callID string) error {
		mu.Lock()
		runID := runs[rr%len(runs)]
		rr++
		mu.Unlock()
		step, _, err := st.BeginStep(runID, callID, "stress", "{}")
		if err != nil {
			return err
		}
		return st.UpdateStep(step.ID, "succeeded", "ok")
	}
	b.read = func() error {
		mu.Lock()
		id := ids[rr%len(ids)]
		mu.Unlock()
		if _, err := st.Get(id); err != nil {
			return err
		}
		_, err := st.List("private", "", "stress-0")
		return err
	}
	// Store 的连接池统计只有包内可见；这里如实标注为不可用，包内基准
	// （store/session/bench_test.go）才是 pool_wait 的权威来源。
	b.stats = func() (int64, int64) { return -1, -1 }
	b.probes = func() (string, string) { return probePragmas(filepath.Join(dir, "session.db")) }
	return b, nil
}

// probePragmas 用一条独立连接读库的 PRAGMA。journal_mode 是文件级持久设置，
// 因此这条连接读到的值就是产品库的真实值；synchronous 是每连接设置，这里读到
// 的是驱动默认值（2=FULL），产品代码不修改它。
func probePragmas(path string) (string, string) {
	db, err := sqlOpen("file:"+filepath.ToSlash(path), 1)
	if err != nil {
		return "?", "?"
	}
	defer db.Close()
	var journal string
	var synchronous int
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil {
		journal = "?"
	}
	label := "?"
	if err := db.QueryRow(`PRAGMA synchronous`).Scan(&synchronous); err == nil {
		label = fmt.Sprint(synchronous) + "(probe)"
	}
	return journal, label
}

func openRawBackend(dir string, conc int, opt rawOptions) (*backend, error) {
	params := []string{}
	if opt.journal != "" {
		params = append(params, "_pragma=journal_mode("+opt.journal+")")
	}
	if opt.sync != "" {
		params = append(params, "_pragma=synchronous("+opt.sync+")")
	}
	params = append(params, "_pragma=busy_timeout(5000)")
	dsn := "file:" + filepath.ToSlash(filepath.Join(dir, "raw.db")) + "?" + strings.Join(params, "&")
	db, err := sqlOpen(dsn, opt.conns)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS agent_steps (id INTEGER PRIMARY KEY AUTOINCREMENT, run_id INTEGER NOT NULL, call_id TEXT NOT NULL, name TEXT NOT NULL, args TEXT NOT NULL, status TEXT NOT NULL, result TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL, UNIQUE(run_id, call_id))`); err != nil {
		db.Close()
		return nil, err
	}
	var rr int
	var mu sync.Mutex
	b := &backend{close: func() { db.Close() }}
	b.step = func(callID string) error {
		mu.Lock()
		runID := int64(rr%conc + 1)
		rr++
		mu.Unlock()
		res, err := db.Exec(`INSERT INTO agent_steps(run_id,call_id,name,args,status,updated_at) VALUES(?,?,?,?,'pending',?)`, runID, callID, "stress", "{}", time.Now().Unix())
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		_, err = db.Exec(`UPDATE agent_steps SET status='succeeded',result='ok',updated_at=? WHERE id=?`, time.Now().Unix(), id)
		return err
	}
	b.read = func() error {
		var n int
		return db.QueryRow(`SELECT COUNT(*) FROM agent_steps`).Scan(&n)
	}
	b.stats = func() (int64, int64) {
		s := db.Stats()
		return s.WaitCount, s.WaitDuration.Milliseconds()
	}
	b.probes = func() (string, string) {
		var journal string
		var synchronous int
		db.QueryRow(`PRAGMA journal_mode`).Scan(&journal)
		db.QueryRow(`PRAGMA synchronous`).Scan(&synchronous)
		return journal, fmt.Sprint(synchronous)
	}
	return b, nil
}

func runWorker(proc int) result {
	res := result{Proc: proc}
	dir := workDir
	if !shared {
		var err error
		dir, err = os.MkdirTemp("", fmt.Sprintf("b5stress-%d-", proc))
		if err != nil {
			res.Error = err.Error()
			return res
		}
		defer os.RemoveAll(dir)
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		res.Error = err.Error()
		return res
	}
	b, err := openStoreBackend(dir, concurrency, rawOpts)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer b.close()
	res.Journal, res.Synchronous = b.probes()

	stepHist := newHistogram()
	readHist := newHistogram()
	var countMu sync.Mutex
	prefix := fmt.Sprintf("p%d-%d", proc, time.Now().UnixNano())

	started := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := newHistogram()
			for i := 0; i < steps; i++ {
				t0 := time.Now()
				err := b.step(fmt.Sprintf("%s-w%d-%d", prefix, w, i))
				local.add(time.Since(t0))
				countMu.Lock()
				if err != nil {
					res.Failures++
					if res.Error == "" {
						res.Error = err.Error()
					}
				} else {
					res.Steps++
				}
				countMu.Unlock()
			}
			local.mergeInto(stepHist.counts)
		}(w)
	}
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := newHistogram()
			for i := 0; i < reads; i++ {
				t0 := time.Now()
				err := b.read()
				local.add(time.Since(t0))
				countMu.Lock()
				if err != nil {
					res.ReadFails++
				} else {
					res.Reads++
				}
				countMu.Unlock()
			}
			local.mergeInto(readHist.counts)
		}()
	}
	wg.Wait()
	res.ElapsedMs = time.Since(started).Milliseconds()
	res.PoolWaits, res.PoolWaitMs = b.stats()
	res.StepHist = stepHist.counts
	res.ReadHist = readHist.counts
	return res
}

var (
	procs       = flag.Int("procs", 6, "父进程模式下并发起多少个进程")
	rounds      = flag.Int("rounds", 1, "父进程模式下重复多少轮")
	concurrency = 4
	steps       = 100
	reads       = 50
	shared      = false
	verbose     = false
	child       = false
	procIndex   = 0
	workDir     = ""
	rawOpts     = rawOptions{}
)

func main() {
	var conc, st, rd int
	flag.IntVar(&conc, "conc", 4, "每个进程内的并发工作者数")
	flag.IntVar(&st, "steps", 100, "每个工作者做的步骤登记次数")
	flag.IntVar(&rd, "reads", 50, "每个工作者做的读次数")
	flag.BoolVar(&shared, "shared", false, "所有进程压同一个数据库目录")
	flag.BoolVar(&verbose, "v", false, "打印每个进程的明细")
	flag.BoolVar(&child, "child", false, "内部使用：以子进程身份跑压测")
	flag.IntVar(&procIndex, "proc", 0, "内部使用：子进程编号")
	flag.StringVar(&workDir, "dir", "", "内部使用：数据库目录")
	flag.StringVar(&rawOpts.engine, "engine", "store", "被测实现：store=产品 Store，raw=同 SQL 的原始库")
	flag.StringVar(&rawOpts.journal, "journal", "", "raw 模式下的 journal_mode")
	flag.StringVar(&rawOpts.sync, "sync", "", "raw 模式下的 synchronous")
	flag.IntVar(&rawOpts.conns, "conns", 1, "raw 模式下的连接数")
	flag.Parse()
	concurrency, steps, reads = conc, st, rd

	if child {
		res := runWorker(procIndex)
		line, err := json.Marshal(res)
		if err != nil {
			fmt.Println(`RESULT {"error":"marshal"}`)
			return
		}
		fmt.Println("RESULT " + string(line))
		return
	}
	os.Exit(runParent())
}

func runParent() int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Println("无法定位自身可执行文件:", err)
		return 1
	}
	sharedDir := ""
	if shared {
		sharedDir, err = os.MkdirTemp("", "b5stress-shared-")
		if err != nil {
			fmt.Println(err)
			return 1
		}
		defer os.RemoveAll(sharedDir)
	}
	fmt.Printf("=== b5stress procs=%d rounds=%d conc=%d steps=%d reads=%d engine=%s shared=%v journal=%q sync=%q conns=%d ===\n",
		*procs, *rounds, concurrency, steps, reads, rawOpts.engine, shared, rawOpts.journal, rawOpts.sync, rawOpts.conns)

	bad := 0
	for round := 1; round <= *rounds; round++ {
		type procOut struct {
			res result
			err error
		}
		out := make(chan procOut, *procs)
		var wg sync.WaitGroup
		wall := time.Now()
		for i := 1; i <= *procs; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				args := []string{
					"-child", fmt.Sprintf("-proc=%d", i), fmt.Sprintf("-conc=%d", concurrency),
					fmt.Sprintf("-steps=%d", steps), fmt.Sprintf("-reads=%d", reads),
					"-engine=" + rawOpts.engine, "-journal=" + rawOpts.journal,
					"-sync=" + rawOpts.sync, fmt.Sprintf("-conns=%d", rawOpts.conns),
				}
				if shared {
					args = append(args, "-shared", "-dir="+sharedDir)
				}
				cmd := exec.Command(exe, args...)
				stdout, err := cmd.StdoutPipe()
				if err != nil {
					out <- procOut{err: err}
					return
				}
				if err := cmd.Start(); err != nil {
					out <- procOut{err: err}
					return
				}
				var res result
				scanner := bufio.NewScanner(stdout)
				scanner.Buffer(make([]byte, 1<<20), 1<<20)
				for scanner.Scan() {
					line := scanner.Text()
					if idx := strings.Index(line, "RESULT "); idx >= 0 {
						if err := json.Unmarshal([]byte(line[idx+len("RESULT "):]), &res); err != nil {
							out <- procOut{err: err}
							return
						}
					}
				}
				if err := cmd.Wait(); err != nil {
					out <- procOut{res: res, err: err}
					return
				}
				out <- procOut{res: res}
			}(i)
		}
		wg.Wait()
		close(out)
		wallMs := time.Since(wall).Milliseconds()

		mergedStep := make([]int64, len(bucketEdges))
		mergedRead := make([]int64, len(bucketEdges))
		var totalSteps, totalReads, failures, readFails int
		var poolWaits, poolWaitMs int64
		var journal, synchronous string
		for po := range out {
			if po.err != nil {
				bad++
				fmt.Printf("round %d: 进程失败: %v\n", round, po.err)
			}
			if po.res.Error != "" {
				bad++
				fmt.Printf("round %d: proc=%d 出错: %s\n", round, po.res.Proc, po.res.Error)
			}
			totalSteps += po.res.Steps
			totalReads += po.res.Reads
			failures += po.res.Failures
			readFails += po.res.ReadFails
			if po.res.PoolWaits >= 0 {
				poolWaits += po.res.PoolWaits
				poolWaitMs += po.res.PoolWaitMs
			}
			journal, synchronous = po.res.Journal, po.res.Synchronous
			for i, c := range po.res.StepHist {
				if i < len(mergedStep) {
					mergedStep[i] += c
				}
			}
			for i, c := range po.res.ReadHist {
				if i < len(mergedRead) {
					mergedRead[i] += c
				}
			}
			if verbose {
				fmt.Printf("  proc=%d steps=%d fail=%d reads=%d read_fail=%d elapsed=%dms p50=%.1f p95=%.1f\n",
					po.res.Proc, po.res.Steps, po.res.Failures, po.res.Reads, po.res.ReadFails, po.res.ElapsedMs,
					percentileOf(po.res.StepHist, 0.5), percentileOf(po.res.StepHist, 0.95))
			}
		}
		secs := float64(wallMs) / 1000
		failRate := 0.0
		if totalSteps+failures > 0 {
			failRate = 100 * float64(failures) / float64(totalSteps+failures)
		}
		poolNote := fmt.Sprintf("%d/%dms", poolWaits, poolWaitMs)
		if poolWaits == 0 && poolWaitMs == 0 {
			poolNote = "n/a (store internals not exported)"
		}
		fmt.Printf("round %d: wall=%.2fs steps=%d fail=%d(%.2f%%) throughput=%.1f steps/s | step p50=%.1fms p95=%.1fms p99=%.1fms | read=%d fail=%d p50=%.1fms p95=%.1fms | pool_wait=%s | journal=%s sync=%s\n",
			round, secs, totalSteps, failures, failRate, float64(totalSteps)/secs,
			percentileOf(mergedStep, 0.5), percentileOf(mergedStep, 0.95), percentileOf(mergedStep, 0.99),
			totalReads, readFails, percentileOf(mergedRead, 0.5), percentileOf(mergedRead, 0.95),
			poolNote, journal, synchronous)
	}
	if bad > 0 {
		return 1
	}
	return 0
}
