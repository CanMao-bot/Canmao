package subagent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultQueueSize 是有界队列容量。子代理任务通常比自动笔记重得多，
	// 16 个待处理已经意味着十几分钟以上的积压；再大只会让结果过期。
	DefaultQueueSize = 16
	// DefaultMaxPerSession 是同一会话的并发上限：两个任务足够“查资料 + 写东西”
	// 并行，又不会把同一会话的模型额度瞬间打满。
	DefaultMaxPerSession = 2
	// DefaultMaxBuildGlobal 是构建类任务的全局并发上限：编译/测试本身会吃满
	// CPU，串行执行比并行更快。
	DefaultMaxBuildGlobal = 1
	// DefaultTimeout 是单个子代理任务的硬上限（15 分钟）。
	DefaultTimeout = 15 * time.Minute
	// DefaultStopTimeout 是停机/取消时等待在途任务退出的上限。
	DefaultStopTimeout = 5 * time.Second
	// DefaultMaxDepth 默认 0：只允许主会话 spawn，子代理里再 spawn 一律拒绝。
	// 最多可配到 1（允许一层嵌套）。
	DefaultMaxDepth = 0
	// maxConfiguredDepth 是硬上限，配置再大也不接受。
	maxConfiguredDepth = 1
	// DefaultDedupTTL 是"同一 scope 同一任务"去重窗口。真机 run=89 在一步之内
	// 连发 3 次 spawn，其中两次 goal 文本完全相同——重复派发只会重复烧 token。
	// 窗口内同一任务只存在一个 task，再 spawn 直接返回已有 task_id。
	DefaultDedupTTL = 10 * time.Minute
)

// Config 是 Manager 的配置。零值由 withDefaults 补齐。
type Config struct {
	QueueSize      int
	MaxPerSession  int
	MaxBuildGlobal int
	DefaultTimeout time.Duration
	StopTimeout    time.Duration
	MaxDepth       int
	// DedupTTL 是重复任务去重窗口，0 用 DefaultDedupTTL（10 分钟）。
	DedupTTL time.Duration
	// DedupKeyMode 决定去重键包含哪些字段（B23）：
	//   task   —— 默认：scope + 归一化 task + goal 摘要（B22 语义不变）；
	//   strict —— 再带上 workdir 与 task_mode，用于同一句任务指向不同仓库的场景；
	//   off    —— 完全关闭去重（排障用，正常运行不建议）。
	// 未知值一律按 task 处理，避免配置写错把去重悄悄关掉。
	DedupKeyMode string
	// DedupKeyFunc 覆盖默认去重键生成；nil 时按 DedupKeyMode 生成。
	DedupKeyFunc func(Spec) string
	Now          func() time.Time
	Logf         func(format string, args ...interface{})
}

func (c Config) withDefaults() Config {
	if c.QueueSize <= 0 {
		c.QueueSize = DefaultQueueSize
	}
	if c.MaxPerSession <= 0 {
		c.MaxPerSession = DefaultMaxPerSession
	}
	if c.MaxBuildGlobal <= 0 {
		c.MaxBuildGlobal = DefaultMaxBuildGlobal
	}
	if c.DefaultTimeout <= 0 {
		c.DefaultTimeout = DefaultTimeout
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = DefaultStopTimeout
	}
	if c.MaxDepth < 0 {
		c.MaxDepth = 0
	}
	if c.MaxDepth > maxConfiguredDepth {
		c.MaxDepth = maxConfiguredDepth
	}
	if c.DedupTTL <= 0 {
		c.DedupTTL = DefaultDedupTTL
	}
	if mode, ok := NormalizeDedupKeyMode(c.DedupKeyMode); ok {
		c.DedupKeyMode = mode
	} else {
		c.DedupKeyMode = DedupKeyTask
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logf == nil {
		c.Logf = log.Printf
	}
	return c
}

// Stats 是运行期计数，便于测试与运维观察。
type Stats struct {
	Submitted int64
	Started   int64
	Completed int64
	// Partial / Undetermined 是 B24 新增的两类终态：前者保住了已有进展，
	// 后者完全没有可确认的进展。两者都不等于 succeeded。
	Partial      int64
	Undetermined int64
	Canceled     int64
	TimedOut     int64
	Failed       int64
	Dropped      int64
	// Deduplicated 是"同一任务重复派发被挡下"的次数。真机 run=89 那种
	// 一步连发三次 spawn 的行为会直接体现在这个计数上。
	Deduplicated int64
}

type task struct {
	id      string
	spec    Spec
	depth   int
	timeout time.Duration
	ctx     context.Context
	cancel  context.CancelFunc

	status     Status
	result     RunResult
	err        error
	queuedAt   time.Time
	startedAt  time.Time
	finishedAt time.Time

	notify     bool
	delivery   Delivery
	deliverOne sync.Once
	done       chan struct{}
	closeOne   sync.Once
}

func (t *task) snapshot() Task {
	promptName := t.spec.Prompt.Preset
	if promptName == "" {
		promptName = t.spec.Prompt.File
	}
	return Task{
		ID:         t.id,
		Status:     t.status,
		Mode:       t.spec.Mode,
		Task:       t.spec.Task,
		Summary:    t.result.Summary,
		Output:     t.result.Output,
		Files:      append([]string(nil), t.result.Files...),
		Error:      errText(t.err),
		Depth:      t.depth,
		Scope:      t.spec.Scope,
		ActorID:    t.spec.ActorID,
		QueuedAt:   t.queuedAt,
		StartedAt:  t.startedAt,
		FinishedAt: t.finishedAt,
		Delivery:   t.delivery,

		TaskMode:      t.spec.TaskMode,
		PromptKind:    t.spec.Prompt.Kind(),
		PromptName:    promptName,
		Model:         t.spec.Model,
		Thinking:      t.spec.Thinking,
		WorkDir:       t.spec.WorkDir,
		Compact:       t.spec.Compact,
		Verdict:       t.result.Verdict,
		VerdictDetail: t.result.VerdictDetail,
		ErrorKind:     t.result.ErrorKind,
		Progress:      t.result.Progress,
		Hook:          copyHook(t.spec.Hook),
		UsageCategory: t.spec.UsageCategory,
	}
}

func copyHook(h *HookTarget) *HookTarget {
	if h == nil {
		return nil
	}
	v := *h
	return &v
}

type counters struct {
	submitted    atomic.Int64
	started      atomic.Int64
	completed    atomic.Int64
	partial      atomic.Int64
	undetermined atomic.Int64
	canceled     atomic.Int64
	timedOut     atomic.Int64
	failed       atomic.Int64
	dropped      atomic.Int64
	dedup        atomic.Int64
}

// CompletionSink receives every terminal task that carries a HookTarget.
// Implementations must be quick (a durable insert) and must not call back into
// the manager synchronously.
type CompletionSink interface {
	TaskCompleted(Task)
}

// Manager 是子代理调度器。零值不可用，必须用 New 构造。
type Manager struct {
	cfg       Config
	runner    Runner
	deliverer Deliverer
	completer CompletionSink

	mu       sync.Mutex
	cond     *sync.Cond
	tasks    map[string]*task
	queue    []*task
	sessions map[string]int // scope key -> running
	builds   int            // running build-mode tasks
	dedup    map[string]dedupEntry

	seq atomic.Int64

	started  bool
	stopping bool
	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan struct{}
	taskWG   sync.WaitGroup

	stats counters
}

// New 构造 Manager。worker 需要显式 Start/Run 才会启动。
func New(cfg Config) *Manager {
	cfg = cfg.withDefaults()
	m := &Manager{
		cfg:      cfg,
		tasks:    map[string]*task{},
		sessions: map[string]int{},
		dedup:    map[string]dedupEntry{},
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
	}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// SetRunner 注入执行器。
func (m *Manager) SetRunner(r Runner) {
	m.mu.Lock()
	m.runner = r
	m.mu.Unlock()
}

// SetDeliverer 注入回投器。为空时结果只能通过 Check 读取（测试/降级）。
func (m *Manager) SetDeliverer(d Deliverer) {
	m.mu.Lock()
	m.deliverer = d
	m.mu.Unlock()
}

// SetCompletionSink 注入完成钩子接收器。为空时钩子事件不会产生。
func (m *Manager) SetCompletionSink(s CompletionSink) {
	m.mu.Lock()
	m.completer = s
	m.mu.Unlock()
}

// MaxDepth 返回允许的嵌套深度。
func (m *Manager) MaxDepth() int { return m.cfg.MaxDepth }

// Limits 是运行期预算快照，供启动日志如实打印（不能写死字符串）。
//
// 嵌套关闭时，同时在跑的模型循环上限就是“每个作用域 MaxPerSession 个 ×
// 作用域数”；打开一层嵌套后，每个在跑任务还能再起一个任务，所以真实上限
// 翻倍。这里把前提一起写出来，避免日志只报一半。
type Limits struct {
	MaxPerSession  int
	MaxBuildGlobal int
	MaxDepth       int
	DefaultTimeout time.Duration
	QueueSize      int
	GoalIterations int
	GoalTokens     int
	// DedupTTL 是重复派发去重窗口，启动日志要如实打印，否则运维看不出它生效值。
	DedupTTL time.Duration
	// DedupKeyMode 是去重键策略（task/strict/off），同样要如实打印。
	DedupKeyMode string
}

// Limits 返回当前生效的预算。
func (m *Manager) Limits() Limits {
	return Limits{
		MaxPerSession:  m.cfg.MaxPerSession,
		MaxBuildGlobal: m.cfg.MaxBuildGlobal,
		MaxDepth:       m.cfg.MaxDepth,
		DefaultTimeout: m.cfg.DefaultTimeout,
		QueueSize:      m.cfg.QueueSize,
		GoalIterations: GoalMaxIterations,
		GoalTokens:     GoalDefaultTokens,
		DedupTTL:       m.cfg.DedupTTL,
		DedupKeyMode:   m.cfg.DedupKeyMode,
	}
}

// Started 表示调度循环是否已启动。
func (m *Manager) Started() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.started
}

// Start 在后台启动调度循环，lifetime 结束时优雅停机。
func (m *Manager) Start(lifetime context.Context) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.mu.Unlock()
	go m.watchLifetime(lifetime)
	go m.runLoop(lifetime)
}

// Run 启动调度循环并阻塞到停止；bot.GoBackground(Run) 可挂进进程生命周期。
func (m *Manager) Run(lifetime context.Context) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		<-lifetime.Done()
		return
	}
	m.started = true
	m.mu.Unlock()
	go m.watchLifetime(lifetime)
	m.runLoop(lifetime)
}

func (m *Manager) watchLifetime(lifetime context.Context) {
	select {
	case <-lifetime.Done():
	case <-m.stopCh:
	}
	m.beginStop()
}

func (m *Manager) beginStop() {
	m.mu.Lock()
	if !m.stopping {
		m.stopping = true
		for _, t := range m.tasks {
			if t.status == StatusRunning && t.cancel != nil {
				t.cancel()
			}
		}
	}
	m.cond.Broadcast()
	m.mu.Unlock()
}

// Spawn 入队一个子代理任务。
// callerDepth 是调用方所在层级：主会话为 0，第一层子代理为 1。
// 配置 MaxDepth=0 时，子代理（callerDepth>=1）再 spawn 会被 ErrDepthLimit 拒绝。
func (m *Manager) Spawn(spec Spec, callerDepth int) (Task, error) {
	normalized, err := NormalizeSpec(spec)
	if err != nil {
		return Task{}, err
	}
	spec = normalized
	if spec.Timeout <= 0 {
		spec.Timeout = m.cfg.DefaultTimeout
	}
	if callerDepth > m.cfg.MaxDepth {
		return Task{}, ErrDepthLimit
	}
	// Hooks are only allowed from the top-level caller. A subagent cannot set
	// its own hook, climb generations, or point at a different conversation.
	if spec.Hook != nil && callerDepth > 0 {
		return Task{}, ErrHookScope
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started {
		return Task{}, ErrNotRunning
	}
	if m.stopping {
		return Task{}, ErrStopped
	}
	if m.runner == nil {
		return Task{}, fmt.Errorf("子代理执行器未配置")
	}
	now := m.cfg.Now()
	key := ""
	if m.cfg.DedupKeyMode != DedupKeyOff {
		key = m.dedupKey(spec)
		if existing := m.reusableLocked(key, now); existing != nil {
			m.stats.dedup.Add(1)
			snap := existing.snapshot()
			m.infof("spawn_dedup scope=%s task_id=%s status=%s mode=%s", spec.Scope.Key(), snap.ID, snap.Status, m.cfg.DedupKeyMode)
			return snap, &DuplicateTaskError{Task: snap}
		}
	}
	if len(m.queue) >= m.cfg.QueueSize {
		m.stats.dropped.Add(1)
		return Task{}, ErrQueueFull
	}
	id := fmt.Sprintf("sa-%d-%d", m.cfg.Now().UnixNano(), m.seq.Add(1))
	t := &task{
		id:       id,
		spec:     spec,
		depth:    callerDepth + 1,
		timeout:  spec.Timeout,
		status:   StatusQueued,
		queuedAt: now,
		notify:   spec.Notify,
		done:     make(chan struct{}),
	}
	m.tasks[id] = t
	m.queue = append(m.queue, t)
	if key != "" {
		m.dedup[key] = dedupEntry{id: id, at: now}
	}
	m.stats.submitted.Add(1)
	m.cond.Signal()
	return t.snapshot(), nil
}

// dedupEntry 记录"这个任务键最近一次派发"。
type dedupEntry struct {
	id string
	at time.Time
}

// 去重键策略。默认 task 保持 B22 语义；strict 在键里再加 workdir 与 task_mode；
// off 关闭去重（只用于排障）。
const (
	DedupKeyTask   = "task"
	DedupKeyStrict = "strict"
	DedupKeyOff    = "off"
)

// NormalizeDedupKeyMode 归一化去重键策略；空值按 task。
func NormalizeDedupKeyMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", DedupKeyTask:
		return DedupKeyTask, true
	case DedupKeyStrict:
		return DedupKeyStrict, true
	case DedupKeyOff:
		return DedupKeyOff, true
	}
	return "", false
}

// dedupKey 按当前配置生成去重键。显式注入的 DedupKeyFunc 优先级最高。
func (m *Manager) dedupKey(spec Spec) string {
	if m.cfg.DedupKeyFunc != nil {
		return m.cfg.DedupKeyFunc(spec)
	}
	key := DedupKey(spec.Scope, spec.Task, spec.Goal)
	if m.cfg.DedupKeyMode == DedupKeyStrict {
		// 同一句"继续开发"指向不同仓库时不是同一个任务，不能并掉。
		key += "\x1d" + normalizeDedupText(spec.WorkDir) + "\x1d" + string(spec.TaskMode)
	}
	return key
}

// DedupKey 把 scope + 归一化 task + goal 摘要压成一个去重键。
// 归一化只做大小写与空白折叠：中文任务描述没有可靠的分词，过度归一化会把
// 不同任务并成一个，那比重复派发更糟。
func DedupKey(scope Scope, task string, goal Goal) string {
	key := scope.Key() + "\x1f" + normalizeDedupText(task)
	if strings.TrimSpace(goal.Criteria) != "" || len(goal.Checks) > 0 {
		key += "\x1e" + normalizeDedupText(goal.Criteria) + "\x1e" + normalizeDedupText(strings.Join(goal.Checks, "\n"))
	}
	return key
}

func normalizeDedupText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

// reusableLocked 判断这个任务键是否还在"不该重复派发"的窗口里：
//
//   - 排队/执行中：重复派发只是浪费队列位，直接返回已有 task_id；
//   - 已完成但结果还没回投（notify 后台任务、delivery 未产生）：重复派发会让
//     用户收到两份结论，也返回已有 task_id；
//   - 没有 notify 的任务是前台 Wait 的，调用方已经拿到结果，允许重新派发。
//
// 同时顺手清理过期条目，避免 map 随进程运行无限增长。
func (m *Manager) reusableLocked(key string, now time.Time) *task {
	for k, entry := range m.dedup {
		if now.Sub(entry.at) > m.cfg.DedupTTL {
			delete(m.dedup, k)
		}
	}
	entry, ok := m.dedup[key]
	if !ok {
		return nil
	}
	t := m.tasks[entry.id]
	if t == nil {
		delete(m.dedup, key)
		return nil
	}
	switch t.status {
	case StatusQueued, StatusRunning:
		return t
	case StatusSucceeded, StatusPartial, StatusUndetermined:
		if t.notify && t.delivery == (Delivery{}) {
			return t
		}
	}
	return nil
}

// Check 返回任务快照。
func (m *Manager) Check(id string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.tasks[id]
	if t == nil {
		return Task{}, ErrNotFound
	}
	return t.snapshot(), nil
}

// Wait 等待任务结束，最多 wait。返回 (快照, 是否已结束)。
func (m *Manager) Wait(ctx context.Context, id string, wait time.Duration) (Task, bool) {
	m.mu.Lock()
	t := m.tasks[id]
	if t == nil {
		m.mu.Unlock()
		return Task{}, false
	}
	done := t.done
	m.mu.Unlock()

	if wait <= 0 {
		wait = m.cfg.DefaultTimeout
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		snap, err := m.Check(id)
		return snap, err == nil
	case <-ctx.Done():
		snap, err := m.Check(id)
		return snap, err == nil && snap.Status.Terminal()
	case <-timer.C:
		snap, _ := m.Check(id)
		// 终态不等于“回投已完成”: done 在 deliver 之后才关闭。调用方拿到的
		// snapshot 里如果还没有 Delivery, 就不能报告 ok=true。
		select {
		case <-done:
			return snap, true
		default:
			return snap, false
		}
	}
}

// EnableDelivery 在“前台等待超时、转为后台”时调用，确保结果仍会推送。
// 若任务恰好在此时已完成，返回 finished=true，调用方应直接展示结果。
func (m *Manager) EnableDelivery(id string) (Task, bool) {
	m.mu.Lock()
	t := m.tasks[id]
	if t == nil {
		m.mu.Unlock()
		return Task{}, false
	}
	t.notify = true
	finished := t.status.Terminal()
	snap := t.snapshot()
	m.mu.Unlock()
	if finished {
		m.deliver(t)
		snap, _ = m.Check(id)
	}
	return snap, finished
}

// EnableDeliveryWithHook 是 EnableDelivery 的 B24c 版本：前台等待超时、转为
// 后台的**同一步**补绑完成钩子，让终态（含失败/超时）去唤醒父会话跑一轮。
//
// 只在转后台这一刻绑是有意的：
//   - 前台窗口内完成的任务不绑钩子——主 agent 本来就在跑，再触发一轮就是一次
//     任务花两份钱，还可能自问自答；
//   - 转后台之后完成的任务必须绑——否则结果只有一条推送，模型不被唤醒。
//
// 若任务在转换瞬间已经终态，则不绑钩子、返回 finished=true，由调用方把结果
// 直接交给模型：同样只产生一次对外输出。h 为空时与 EnableDelivery 完全一致。
func (m *Manager) EnableDeliveryWithHook(id string, h *HookTarget) (Task, bool) {
	if h == nil || !h.Valid() {
		return m.EnableDelivery(id)
	}
	m.mu.Lock()
	t := m.tasks[id]
	if t == nil {
		m.mu.Unlock()
		return Task{}, false
	}
	if t.status.Terminal() {
		snap := t.snapshot()
		m.mu.Unlock()
		return snap, true
	}
	t.spec.Hook = copyHook(h)
	t.notify = true
	snap := t.snapshot()
	m.mu.Unlock()
	return snap, false
}

// Cancel 取消任务。运行中的任务会真正 cancel 底层 context，并等待其退出
// （最多 StopTimeout）。重复取消安全。
func (m *Manager) Cancel(ctx context.Context, id string) (Task, error) {
	m.mu.Lock()
	t := m.tasks[id]
	if t == nil {
		m.mu.Unlock()
		return Task{}, ErrNotFound
	}
	switch t.status {
	case StatusQueued:
		m.removeQueuedLocked(t)
		t.status = StatusCanceled
		t.finishedAt = m.cfg.Now()
		m.closeDoneLocked(t)
		snap := t.snapshot()
		m.stats.canceled.Add(1)
		m.mu.Unlock()
		return snap, nil
	case StatusRunning:
		cancel := t.cancel
		done := t.done
		m.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		timer := time.NewTimer(m.cfg.StopTimeout)
		defer timer.Stop()
		select {
		case <-done:
			snap, _ := m.Check(id)
			return snap, nil
		case <-ctx.Done():
			snap, _ := m.Check(id)
			return snap, ctx.Err()
		case <-timer.C:
			snap, _ := m.Check(id)
			return snap, fmt.Errorf("取消已发出，但任务在 %s 内未退出", m.cfg.StopTimeout)
		}
	default:
		snap := t.snapshot()
		m.mu.Unlock()
		return snap, nil
	}
}

// Stop 停止接收新任务、取消在途任务并等待调度循环退出。
func (m *Manager) Stop(ctx context.Context) error {
	m.mu.Lock()
	started := m.started
	m.mu.Unlock()
	if !started {
		return nil
	}
	m.stopOnce.Do(func() { close(m.stopCh) })
	m.beginStop()
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stats 返回计数快照。
func (m *Manager) Stats() Stats {
	return Stats{
		Submitted: m.stats.submitted.Load(),
		Started:   m.stats.started.Load(),
		Completed: m.stats.completed.Load(),

		Partial:      m.stats.partial.Load(),
		Undetermined: m.stats.undetermined.Load(),
		Canceled:     m.stats.canceled.Load(),
		TimedOut:     m.stats.timedOut.Load(),
		Failed:       m.stats.failed.Load(),
		Dropped:      m.stats.dropped.Load(),

		Deduplicated: m.stats.dedup.Load(),
	}
}

func (m *Manager) runLoop(lifetime context.Context) {
	defer close(m.done)
	for {
		m.mu.Lock()
		for !m.stopping && !m.hasStartableLocked() {
			m.cond.Wait()
		}
		if m.stopping {
			m.drainLocked()
			m.mu.Unlock()
			// 在途任务已经在 beginStop 里 cancel；等它们真正退出。
			m.taskWG.Wait()
			return
		}
		t := m.popStartableLocked()
		m.startLocked(t, lifetime)
		m.mu.Unlock()
	}
}

func (m *Manager) hasStartableLocked() bool {
	for _, t := range m.queue {
		if m.canStartLocked(t) {
			return true
		}
	}
	return false
}

func (m *Manager) canStartLocked(t *task) bool {
	if t.status != StatusQueued {
		return false
	}
	if m.sessions[t.spec.Scope.Key()] >= m.cfg.MaxPerSession {
		return false
	}
	if t.spec.Mode == ModeBuild && m.builds >= m.cfg.MaxBuildGlobal {
		return false
	}
	return true
}

func (m *Manager) popStartableLocked() *task {
	for i, t := range m.queue {
		if m.canStartLocked(t) {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			return t
		}
	}
	return nil
}

func (m *Manager) startLocked(t *task, lifetime context.Context) {
	ctx, cancel := context.WithTimeout(lifetime, t.timeout)
	t.ctx = ctx
	t.cancel = cancel
	t.status = StatusRunning
	t.startedAt = m.cfg.Now()
	m.sessions[t.spec.Scope.Key()]++
	if t.spec.Mode == ModeBuild {
		m.builds++
	}
	m.stats.started.Add(1)
	m.taskWG.Add(1)
	go m.runTask(t)
}

func (m *Manager) runTask(t *task) {
	defer m.taskWG.Done()
	req := RunRequest{
		TaskID:  t.id,
		Task:    t.spec.Task,
		Mode:    t.spec.Mode,
		Summary: t.spec.Summary,
		Scope:   t.spec.Scope,
		ActorID: t.spec.ActorID,
		Depth:   t.depth,

		Prompt:   t.spec.Prompt,
		Model:    t.spec.Model,
		Thinking: t.spec.Thinking,
		Compact:  t.spec.Compact,
		WorkDir:  t.spec.WorkDir,

		WorkDirAllowUnmarked: t.spec.WorkDirAllowUnmarked,
		TaskMode:             t.spec.TaskMode,
		Goal:                 t.spec.Goal,
		Timeout:              t.timeout,
		UsageCategory:        t.spec.UsageCategory,
	}
	res, err := m.runner.Run(t.ctx, req)

	m.mu.Lock()
	t.result = res
	t.err = err
	t.finishedAt = m.cfg.Now()
	switch {
	case err == nil:
		switch res.Outcome {
		case StatusPartial:
			t.status = StatusPartial
			m.stats.partial.Add(1)
			m.warnf("task_partial id=%s depth=%d summary=%s", t.id, t.depth, clampRunes(res.Summary, 200))
		case StatusUndetermined:
			t.status = StatusUndetermined
			m.stats.undetermined.Add(1)
			m.warnf("task_undetermined id=%s depth=%d summary=%s", t.id, t.depth, clampRunes(res.Summary, 200))
		default:
			t.status = StatusSucceeded
			m.stats.completed.Add(1)
		}
	case errors.Is(t.ctx.Err(), context.DeadlineExceeded):
		t.status = StatusTimeout
		m.stats.timedOut.Add(1)
		m.warnf("task_timeout id=%s depth=%d", t.id, t.depth)
	case errors.Is(t.ctx.Err(), context.Canceled):
		t.status = StatusCanceled
		m.stats.canceled.Add(1)
	default:
		t.status = StatusFailed
		m.stats.failed.Add(1)
		m.warnf("task_failed id=%s err=%v", t.id, err)
	}
	notify := t.notify
	status := t.status
	snap := t.snapshot()
	sink := m.completer
	m.mu.Unlock()

	// 绑了钩子就不再单独回投：钩子那一轮本身就是对外输出，两条都发等于同一个
	// 终态说两遍（还可能一次结论、一次“接着处理”自问自答）。只有回投器真的
	// 接上了(sink != nil)才让位，否则宁可走回投也别把结果弄丢。
	hooked := snap.Hook != nil && sink != nil
	if notify && status != StatusCanceled && !hooked {
		m.deliver(t)
	}
	// 钩子只记录终态事件；真正的模型轮次由 hooks 服务合并后执行。
	if sink != nil && snap.Hook != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					m.warnf("hook_panic id=%s err=%v", snap.ID, r)
				}
			}()
			sink.TaskCompleted(snap)
		}()
	}

	m.mu.Lock()
	m.releaseLocked(t)
	m.closeDoneLocked(t)
	m.cond.Broadcast()
	m.mu.Unlock()
}

func (m *Manager) releaseLocked(t *task) {
	key := t.spec.Scope.Key()
	if m.sessions[key] > 0 {
		m.sessions[key]--
		if m.sessions[key] == 0 {
			delete(m.sessions, key)
		}
	}
	if t.spec.Mode == ModeBuild && m.builds > 0 {
		m.builds--
	}
}

func (m *Manager) deliver(t *task) {
	m.mu.Lock()
	d := m.deliverer
	m.mu.Unlock()
	if d == nil {
		return
	}
	t.deliverOne.Do(func() {
		snap, err := m.Check(t.id)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var result Delivery
		func() {
			defer func() {
				if r := recover(); r != nil {
					result = Delivery{Error: fmt.Sprintf("回投 panic: %v", r)}
				}
			}()
			result = d.Deliver(ctx, snap)
		}()
		m.mu.Lock()
		t.delivery = result
		m.mu.Unlock()
		if result.Pushed {
			m.debugf("delivered id=%s", t.id)
		} else if result.FallbackPath != "" {
			m.warnf("push_failed id=%s fallback=%s err=%s", t.id, result.FallbackPath, result.Error)
		} else {
			m.warnf("push_failed id=%s no_fallback err=%s", t.id, result.Error)
		}
	})
}

func (m *Manager) drainLocked() {
	for _, t := range m.queue {
		if t.status == StatusQueued {
			t.status = StatusCanceled
			t.finishedAt = m.cfg.Now()
			m.closeDoneLocked(t)
			m.stats.dropped.Add(1)
			m.stats.canceled.Add(1)
			m.warnf("shutdown dropped_queued id=%s", t.id)
		}
	}
	m.queue = nil
}

func (m *Manager) removeQueuedLocked(t *task) {
	for i, q := range m.queue {
		if q == t {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			return
		}
	}
}

func (m *Manager) closeDoneLocked(t *task) {
	t.closeOne.Do(func() { close(t.done) })
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (m *Manager) debugf(format string, args ...interface{}) {
	m.cfg.Logf("DEBUG subagent: "+format, args...)
}

func (m *Manager) warnf(format string, args ...interface{}) {
	m.cfg.Logf("WARN subagent: "+format, args...)
}

// infof 是命中重复派发这类“正常但需要留痕”的事件，不升级成 WARN。
func (m *Manager) infof(format string, args ...interface{}) {
	m.cfg.Logf("INFO subagent: "+format, args...)
}
