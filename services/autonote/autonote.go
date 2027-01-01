// Package autonote 在后台把一段对话蒸馏成 memfile 笔记。
//
// 设计目标按优先级排列：
//  1. 绝不占用用户可感知的回复路径：提交只做一次非阻塞入队，模型调用全部
//     在独立 worker 里完成，主链路不等待、不感知；
//  2. 有界：队列满时按“丢最旧”处理并记 WARN，投递方永不阻塞，内存不随
//     消息量增长；
//  3. 幂等：每个会话持久化水位（已处理到第几条消息），重启后继续而不重复；
//  4. 便宜：蒸馏走独立的小模型（memory.auto_model），失败重试有上限；
//  5. 不写噪音：纯表情/单字/没有新增事实的段落直接跳过并记 DEBUG。
//
// 作用域隔离：每个 scope（群 / 私聊，按 session_mode 决定是否再按用户拆分）
// 拥有独立的 memfile 根目录，笔记物理上不可能被另一个 scope 的检索读到。
package autonote

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gobot/store/memfile"
)

const (
	// DefaultInterval 是默认的自动蒸馏间隔（按用户发言轮次计）。
	DefaultInterval = 5
	// DefaultQueueSize 是有界队列容量。5 轮一篇、单 worker 处理，16 个待处理
	// 任务已经相当于约 80 轮对话的积压；再大说明模型长时间不可用，旧笔记的
	// 价值也随之下降，丢最旧比无限堆内存更合适。
	DefaultQueueSize = 16
	// DefaultMaxMessages / DefaultMaxRunes 限制单次蒸馏的输入规模。
	DefaultMaxMessages = 200
	DefaultMaxRunes    = 12000
	// DefaultRetries 是模型/解析失败的额外重试次数（总共尝试 Retries+1 次）。
	DefaultRetries = 2
	// DefaultJobTimeout 是单次蒸馏（含重试）的硬上限。
	DefaultJobTimeout = 90 * time.Second
	// DefaultStopTimeout 是优雅停机时等待在途任务的默认上限。
	DefaultStopTimeout = 5 * time.Second
	maxBodyRunes       = 6000
)

// Model 是蒸馏用的最小模型接口。生产实现走 services/ai 的 client，
// 测试注入确定性 fake；包本身不依赖任何 LLM SDK。
type Model interface {
	Complete(ctx context.Context, system, user string) (string, error)
}

// Watermarks 是水位存储接口。签名保持原始类型，store/notewm 可直接实现。
type Watermarks interface {
	Get(key string) (seq int, digest string, ok bool)
	Put(key string, seq int, digest string) error
}

// Scope 是一篇笔记的可见范围。
type Scope struct {
	Kind    string // group / private
	GroupID string
	UserID  string // 仅 group+separate 模式才有值
}

// Key 是写进 frontmatter 与检索过滤器的规范化标识。
func (s Scope) Key() string {
	switch s.Kind {
	case "group":
		if strings.TrimSpace(s.UserID) != "" {
			return "group:" + s.GroupID + ":user:" + s.UserID
		}
		return "group:" + s.GroupID
	default:
		return "private:" + s.UserID
	}
}

// Valid 判断作用域是否可用；缺失真实标识时一律不写，避免出现“全局笔记”。
func (s Scope) Valid() bool {
	switch s.Kind {
	case "group":
		return strings.TrimSpace(s.GroupID) != ""
	case "private":
		return strings.TrimSpace(s.UserID) != ""
	}
	return false
}

// Message 是蒸馏输入的最小消息结构（与 store/session.Message 解耦）。
type Message struct {
	Role    string
	Content string
	Time    int64
}

// Request 是一次蒸馏请求。Manual=true 时忽略间隔阈值（人工 /笔记）。
type Request struct {
	Scope     Scope
	SessionID int64
	Messages  []Message
	Manual    bool
}

// Result 是一次蒸馏的结果，供命令回复与测试断言使用。
type Result struct {
	Wrote    bool
	Path     string
	Index    string
	Skipped  bool
	Reason   string
	Attempts int
}

// Snapshot 是运行期计数，便于测试与运维观察。
type Snapshot struct {
	Submitted int64
	Dropped   int64
	Processed int64
	Distilled int64
	Skipped   int64
	Failed    int64
}

// Config 是服务配置。
type Config struct {
	Enabled     bool
	Interval    int
	Root        string // 每个作用域子目录的父目录（生产为 <files_dir>/scopes）
	QueueSize   int
	MaxMessages int
	MaxRunes    int
	Retries     int
	JobTimeout  time.Duration
	StopTimeout time.Duration
	Vectorizer  memfile.Vectorizer
	Now         func() time.Time
	Logf        func(format string, args ...interface{})
}

func (c Config) withDefaults() Config {
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.QueueSize <= 0 {
		c.QueueSize = DefaultQueueSize
	}
	if c.MaxMessages <= 0 {
		c.MaxMessages = DefaultMaxMessages
	}
	if c.MaxRunes <= 0 {
		c.MaxRunes = DefaultMaxRunes
	}
	if c.Retries < 0 {
		c.Retries = 0
	}
	if c.Retries == 0 {
		c.Retries = DefaultRetries
	}
	if c.JobTimeout <= 0 {
		c.JobTimeout = DefaultJobTimeout
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = DefaultStopTimeout
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logf == nil {
		c.Logf = log.Printf
	}
	return c
}

type job struct {
	req Request
}

type counters struct {
	submitted atomic.Int64
	dropped   atomic.Int64
	processed atomic.Int64
	distilled atomic.Int64
	skipped   atomic.Int64
	failed    atomic.Int64
}

// Service 是自动笔记服务。零值不可用，必须用 New 构造。
type Service struct {
	cfg   Config
	model Model

	marks  Watermarks
	mu     sync.Mutex
	scopes map[string]*memfile.FS
	sess   map[string]*sync.Mutex

	queue    chan job
	stopCh   chan struct{}
	stopOnce sync.Once
	done     chan struct{}
	// stopWait 在 Stop 真正进入“等待在途任务”时关闭, 供测试做事件同步,
	// 避免用 sleep/墙钟猜测 Stop 是否已经开始等待。
	stopWait     chan struct{}
	stopWaitOnce sync.Once

	started  bool
	stopping bool
	subMu    sync.Mutex
	pending  atomic.Int64
	inFlight atomic.Int64

	stats counters
}

// New 构造服务。worker 需要显式 Run/Start 才会启动；未启动时只有
// DistillNow（人工触发）可用。
func New(cfg Config) *Service {
	cfg = cfg.withDefaults()
	return &Service{
		cfg:      cfg,
		marks:    newMemoryWatermarks(),
		scopes:   map[string]*memfile.FS{},
		sess:     map[string]*sync.Mutex{},
		queue:    make(chan job, cfg.QueueSize),
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
		stopWait: make(chan struct{}),
	}
}

// SetModel 注入蒸馏模型（生产环境是独立小模型的适配器）。
func (s *Service) SetModel(m Model) {
	s.mu.Lock()
	s.model = m
	s.mu.Unlock()
}

// SetWatermarks 注入持久化水位；为空时退化为进程内水位（仅测试/降级用）。
func (s *Service) SetWatermarks(w Watermarks) {
	if w == nil {
		return
	}
	s.mu.Lock()
	s.marks = w
	s.mu.Unlock()
}

// Enabled 表示自动路径是否开启（人工触发不受它影响）。
func (s *Service) Enabled() bool { return s.cfg.Enabled }

// Interval 返回自动蒸馏间隔（用户发言轮次）。
func (s *Service) Interval() int { return s.cfg.Interval }

// Observe 是自动路径的唯一入口：只做一次非阻塞入队，不做任何模型调用。
// 返回 false 表示未入队（关闭/作用域非法/队列满且丢弃新任务）。
func (s *Service) Observe(req Request) bool {
	if !s.cfg.Enabled {
		return false
	}
	if !req.Scope.Valid() {
		s.debugf("skip reason=invalid_scope sess=%d", req.SessionID)
		return false
	}
	return s.submit(job{req: req})
}

// submit 实现有界队列 + 显式丢弃策略：队列满时丢最旧的任务（最新的对话
// 信息价值最高），并记 WARN；绝不阻塞调用方，也绝不无界增长。
func (s *Service) submit(j job) bool {
	select {
	case <-s.stopCh:
		s.debugf("skip reason=stopped sess=%d", j.req.SessionID)
		return false
	default:
	}
	s.subMu.Lock()
	defer s.subMu.Unlock()
	s.stats.submitted.Add(1)
	select {
	case s.queue <- j:
		s.pending.Add(1)
		return true
	default:
	}
	select {
	case old := <-s.queue:
		s.stats.dropped.Add(1)
		s.pending.Add(-1)
		s.warnf("queue_full dropped_oldest sess=%d", old.req.SessionID)
	default:
	}
	select {
	case s.queue <- j:
		s.pending.Add(1)
		return true
	default:
		s.stats.dropped.Add(1)
		s.warnf("queue_full dropped_new sess=%d", j.req.SessionID)
		return false
	}
}

// Start 在后台启动 worker，并在 lifetime 结束时自动优雅停机。
func (s *Service) Start(lifetime context.Context) {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go s.runLoop(lifetime)
}

// Run 启动 worker 并阻塞到停止。bot.GoBackground(Run) 可把它挂进进程生命周期。
func (s *Service) Run(lifetime context.Context) {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		<-lifetime.Done()
		return
	}
	s.started = true
	s.mu.Unlock()
	s.runLoop(lifetime)
}

func (s *Service) runLoop(lifetime context.Context) {
	defer close(s.done)

	for {
		select {
		case <-lifetime.Done():
			s.drain("lifetime")
			s.warnf("shutdown reason=lifetime")
			return
		case <-s.stopCh:
			s.drain("stop")
			s.warnf("shutdown reason=stop")
			return
		case j := <-s.queue:
			s.runJob(lifetime, j)
		}
	}
}

// drain 在停机时清空未开始的任务：它们还没有消耗模型额度，内容也没有丢——
// 水位没有推进，下次运行会重新发现这段待处理对话。这里只为让 pending 归零
// 并留下可审计的 WARN。
func (s *Service) drain(reason string) {
	for {
		select {
		case j := <-s.queue:
			s.pending.Add(-1)
			s.stats.dropped.Add(1)
			s.warnf("shutdown dropped_queued sess=%d reason=%s", j.req.SessionID, reason)
		default:
			return
		}
	}
}

func (s *Service) runJob(lifetime context.Context, j job) {
	defer s.pending.Add(-1)
	defer s.stats.processed.Add(1)
	s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	ctx, cancel := context.WithTimeout(lifetime, s.cfg.JobTimeout)
	defer cancel()
	s.run(ctx, j.req)
}

func (s *Service) run(ctx context.Context, req Request) {
	defer func() {
		if r := recover(); r != nil {
			s.stats.failed.Add(1)
			s.warnf("panic sess=%d err=%v", req.SessionID, r)
		}
	}()
	res, err := s.Process(ctx, req)
	if err != nil {
		s.stats.failed.Add(1)
		s.warnf("failed sess=%d err=%v", req.SessionID, err)
		return
	}
	if res.Wrote {
		s.stats.distilled.Add(1)
		s.debugf("wrote sess=%d path=%s", req.SessionID, res.Path)
	} else {
		s.stats.skipped.Add(1)
		s.debugf("skip sess=%d reason=%s", req.SessionID, res.Reason)
	}
}

// DistillNow 是人工触发路径：同步执行，与自动路径共用 Process。
func (s *Service) DistillNow(ctx context.Context, req Request) (*Result, error) {
	if !req.Scope.Valid() {
		return nil, fmt.Errorf("缺少会话作用域，无法生成笔记")
	}
	s.pending.Add(1)
	defer s.pending.Add(-1)
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, s.cfg.JobTimeout)
	defer cancel()
	return s.Process(runCtx, req)
}

// Stop 停止接收新任务并等待 worker 退出/在途任务完成；超时会记日志并返回
// ctx.Err()。重复调用安全。
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil
	}
	s.stopping = true
	started := s.started
	s.mu.Unlock()
	s.stopOnce.Do(func() { close(s.stopCh) })
	if !started {
		s.stopWaitOnce.Do(func() { close(s.stopWait) })
		return nil
	}
	s.stopWaitOnce.Do(func() { close(s.stopWait) })
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		s.warnf("stop_timeout in_flight=%d", s.inFlight.Load())
		return ctx.Err()
	}
}

// WaitIdle 等待队列清空且在途任务结束（测试与运维用）。
func (s *Service) WaitIdle(ctx context.Context) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.pending.Load() == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Stats 返回当前计数快照。
func (s *Service) Stats() Snapshot {
	return Snapshot{
		Submitted: s.stats.submitted.Load(),
		Dropped:   s.stats.dropped.Load(),
		Processed: s.stats.processed.Load(),
		Distilled: s.stats.distilled.Load(),
		Skipped:   s.stats.skipped.Load(),
		Failed:    s.stats.failed.Load(),
	}
}

func (s *Service) sessionLock(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.sess[key]
	if l == nil {
		l = &sync.Mutex{}
		s.sess[key] = l
	}
	return l
}

// fsFor 返回某个作用域独立的 memfile 根，首次使用时创建布局。
func (s *Service) fsFor(scopeKey string) (*memfile.FS, error) {
	dir := scopeDirName(scopeKey)
	s.mu.Lock()
	if fs := s.scopes[dir]; fs != nil {
		s.mu.Unlock()
		return fs, nil
	}
	s.mu.Unlock()

	fs, err := memfile.New(filepath.Join(s.cfg.Root, dir))
	if err != nil {
		return nil, err
	}
	if err := fs.EnsureLayout(); err != nil {
		return nil, err
	}
	fs.SetSearcher(memfile.NewHybridSearcher(fs, s.cfg.Vectorizer))

	s.mu.Lock()
	defer s.mu.Unlock()
	if existing := s.scopes[dir]; existing != nil {
		return existing, nil
	}
	s.scopes[dir] = fs
	return fs, nil
}

func (s *Service) now() time.Time { return s.cfg.Now() }

func (s *Service) debugf(format string, args ...interface{}) {
	s.cfg.Logf("DEBUG autonote: "+format, args...)
}

func (s *Service) warnf(format string, args ...interface{}) {
	s.cfg.Logf("WARN autonote: "+format, args...)
}
