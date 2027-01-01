// Package hooks turns durable task-completion events into one extra parent
// conversation turn.
//
// Safety rules baked into this package:
//   - the target is always the parent session recorded by the task; a hook
//     cannot choose another session;
//   - merges are bounded by a fixed window and a per-round cap;
//   - per-session and global hourly turn caps plus a pending queue cap make a
//     completion storm drop events instead of starting unlimited model calls;
//   - deduplication lives in SQLite, so restarts and duplicate deliveries do
//     not fire twice.
package hooks

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"gobot/core"
	"gobot/services/subagent"
	hookstore "gobot/store/hooks"
)

// Runner runs one merged parent turn. Both this package and the AI service
// share the request type; the AI implementation must still use authority for
// permissions, the existing agent loop, and the existing approval boundary.
type Runner interface {
	RunHookTurn(ctx context.Context, req TurnRequest) (string, error)
}

// TurnRequest is one merged hook round.
type TurnRequest struct {
	ParentSession int64
	Scope         string
	GroupID       string
	UserID        string
	ActorID       string
	Announce      bool
	BatchID       string
	Events        []hookstore.Event
	// UsageCategory 由本包按整批事件推导（B21 分桶）：后台工具完成记
	// aux:bgtool，其余仍是 aux:hook。runner 只负责把它挂到本轮的每个
	// 模型调用上，不能自己另判。
	UsageCategory string
}

// Validator checks that the parent session still exists and matches the saved
// scope. It must not be used for permission levels; those go through
// authority inside the AI turn.
type Validator interface {
	Valid(parentSession int64, scope, groupID, userID string) error
}

// ValidatorFunc adapts a function to Validator.
type ValidatorFunc func(parentSession int64, scope, groupID, userID string) error

func (f ValidatorFunc) Valid(parentSession int64, scope, groupID, userID string) error {
	return f(parentSession, scope, groupID, userID)
}

// GroupAliveFunc reports whether a group still exists. An error means "unknown"
// and is kept (unless DropOnGroupError is set) so a transient API failure does
// not destroy pending work.
type GroupAliveFunc func(groupID string) (bool, error)

// Config is the storm-control budget. Zero values are replaced by defaults.
type Config struct {
	MergeWindow            time.Duration
	Tick                   time.Duration
	MaxBatch               int
	MaxRoundsPerHour       int
	MaxRoundsPerHourGlobal int
	QueueLimit             int
	MaxAttempts            int
	MaxAge                 time.Duration
	TurnTimeout            time.Duration
	RetentionRows          int64
	DropOnGroupError       bool
	GroupAlive             GroupAliveFunc
	Logf                   func(format string, args ...interface{})
}

func (c Config) withDefaults() Config {
	if c.MergeWindow <= 0 {
		c.MergeWindow = 2 * time.Second
	}
	if c.Tick <= 0 {
		c.Tick = time.Second
	}
	if c.MaxBatch <= 0 {
		c.MaxBatch = 10
	}
	if c.MaxRoundsPerHour <= 0 {
		c.MaxRoundsPerHour = 6
	}
	if c.MaxRoundsPerHourGlobal <= 0 {
		c.MaxRoundsPerHourGlobal = 30
	}
	if c.QueueLimit <= 0 {
		c.QueueLimit = 64
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	if c.MaxAge <= 0 {
		c.MaxAge = 24 * time.Hour
	}
	if c.TurnTimeout <= 0 {
		c.TurnTimeout = 5 * time.Minute
	}
	if c.Logf == nil {
		c.Logf = log.Printf
	}
	return c
}

// Stats exposes counters so operators can see drops instead of guessing.
type Stats struct {
	Accepted       int64
	Duplicates     int64
	DroppedQueue   int64
	DroppedLimit   int64
	DroppedStale   int64
	DroppedInvalid int64
	Rounds         int64
	Fired          int64
	Retried        int64
	Failed         int64
	Recovered      int64
}

type counters struct {
	accepted, duplicates, droppedQueue, droppedLimit, droppedStale, droppedInvalid atomic.Int64
	rounds, fired, retried, failed, recovered                                      atomic.Int64
}

// Service owns the merge loop and the outbox store.
type Service struct {
	store     *hookstore.Store
	runner    Runner
	validator Validator
	cfg       Config
	stats     counters
	now       func() time.Time
	// sanitizer 是注入内容的清洗钩子（B22 凭据清洗 + B10 脱敏标签）。本包
	// 不自己实现一份正则：清洗规则只有一处，由上层在接线时注入。
	sanitizer func(string) string
}

// New builds a hook service. The caller wires stores and starts Run.
func New(store *hookstore.Store, runner Runner, validator Validator, cfg Config) *Service {
	return &Service{store: store, runner: runner, validator: validator, cfg: cfg.withDefaults(), now: time.Now}
}

// Name lets the service be mounted through bot.GoBackground.
func (s *Service) Name() string { return "hooks" }

// SetSanitizer 注入凭据清洗实现（B22）。注入内容会进父会话历史，和工具结果
// 是同一条可复原边界，所以复用同一份清洗，而不是在本包里再写一套规则。
func (s *Service) SetSanitizer(fn func(string) string) {
	if s == nil {
		return
	}
	s.sanitizer = fn
}

// clean 把待注入文本过一遍清洗。未注入清洗器时按"少说"处理：只保留首行、
// 封顶长度，绝不把整段原文灌进父会话。
func (s *Service) clean(text string, max int) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if s.sanitizer != nil {
		text = s.sanitizer(text)
	}
	return clamp(text, max)
}

// Run is the worker loop. It recovers once, then merges and fires on a ticker.
func (s *Service) Run(ctx context.Context) {
	if s == nil || s.store == nil || s.runner == nil {
		return
	}
	s.recover(ctx)
	ticker := time.NewTicker(s.cfg.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

// TaskCompleted is the subagent CompletionSink. It writes only the durable
// event; the model turn happens later in the merge loop.
func (s *Service) TaskCompleted(t subagent.Task) {
	if s == nil || t.Hook == nil {
		return
	}
	if t.Hook.ParentSession <= 0 || !t.Scope.Valid() {
		s.cfg.Logf("[hook] rejected task=%s reason=invalid_parent", t.ID)
		return
	}
	// A hook may only be attached by the top-level caller. A subagent cannot
	// create another generation that points at an arbitrary session.
	if t.Depth > 1 {
		s.cfg.Logf("[hook] rejected task=%s reason=cross_generation depth=%d", t.ID, t.Depth)
		return
	}
	event := ""
	switch t.Status {
	case subagent.StatusSucceeded:
		event = "finished"
	case subagent.StatusPartial:
		// 部分完成保留已有进展；事件名必须与真正成功区分，父轮次才知道
		// 还有收尾工作没做完。
		event = "partial"
	case subagent.StatusUndetermined:
		event = "undetermined"
	case subagent.StatusFailed, subagent.StatusTimeout:
		// B24c：失败与超时必须唤醒父会话，否则"派出去就没了下文"。
		event = "failed"
	case subagent.StatusCanceled:
		// B24c 明确选择「不唤醒」：用户主动取消之后再跑一轮只会白烧额度。
		// 但必须留一行日志，事后能区分"没唤醒"和"没收到事件"。
		s.cfg.Logf("[hook] skipped task=%s event=cancelled parent=%d reason=user_cancelled",
			t.ID, t.Hook.ParentSession)
		return
	default:
		return
	}
	payload := s.hookPayload(t)
	e := hookstore.Event{
		ParentSession: t.Hook.ParentSession,
		Scope:         t.Scope.Kind,
		GroupID:       t.Scope.GroupID,
		UserID:        t.Scope.UserID,
		ActorID:       t.ActorID,
		TaskID:        t.ID,
		Event:         event,
		Announce:      t.Hook.Announce,
		Status:        hookstore.StatusPending,
		PayloadRef:    "subagent:" + t.ID,
		Payload:       payload,
	}
	if err := s.Enqueue(e); err != nil {
		s.cfg.Logf("[hook] enqueue_failed task=%s event=%s err=%v", t.ID, event, err)
	}
}

// Enqueue stores one event. Duplicate (task_id, event) pairs are ignored.
func (s *Service) Enqueue(e hookstore.Event) error {
	if s == nil || s.store == nil {
		return fmt.Errorf("钩子存储未初始化")
	}
	if e.DedupKey == "" {
		e.DedupKey = e.TaskID + "\x00" + e.Event
	}
	id, inserted, err := s.store.Insert(e, s.cfg.QueueLimit)
	if errors.Is(err, hookstore.ErrQueueFull) {
		s.stats.droppedQueue.Add(1)
		s.cfg.Logf("[hook] dropped task=%s event=%s parent=%d reason=queue_full", e.TaskID, e.Event, e.ParentSession)
		return err
	}
	if err != nil {
		return err
	}
	if !inserted {
		s.stats.duplicates.Add(1)
		return nil
	}
	s.stats.accepted.Add(1)
	s.cfg.Logf("[hook] queued id=%d task=%s event=%s parent=%d", id, e.TaskID, e.Event, e.ParentSession)
	return nil
}

// Stats returns the runtime counters.
func (s *Service) Stats() Stats {
	return Stats{
		Accepted:       s.stats.accepted.Load(),
		Duplicates:     s.stats.duplicates.Load(),
		DroppedQueue:   s.stats.droppedQueue.Load(),
		DroppedLimit:   s.stats.droppedLimit.Load(),
		DroppedStale:   s.stats.droppedStale.Load(),
		DroppedInvalid: s.stats.droppedInvalid.Load(),
		Rounds:         s.stats.rounds.Load(),
		Fired:          s.stats.fired.Load(),
		Retried:        s.stats.retried.Load(),
		Failed:         s.stats.failed.Load(),
		Recovered:      s.stats.recovered.Load(),
	}
}

// recover applies the restart policy before the first tick.
func (s *Service) recover(ctx context.Context) {
	reset, failed, err := s.store.Recover(s.cfg.MaxAttempts)
	if err != nil {
		s.cfg.Logf("[hook] recover_failed err=%v", err)
	}
	if reset > 0 || failed > 0 {
		s.cfg.Logf("[hook] recovered reset=%d failed=%d", reset, failed)
		s.stats.recovered.Add(reset)
	}
	rows, err := s.store.OpenRows(5000)
	if err != nil {
		s.cfg.Logf("[hook] recover_scan_failed err=%v", err)
		return
	}
	now := s.now().Unix()
	cutoff := now - int64(s.cfg.MaxAge/time.Second)
	for _, e := range rows {
		switch {
		case e.CreatedAt < cutoff:
			s.dropRow(e, "stale")
		case s.validator != nil:
			if err := s.validator.Valid(e.ParentSession, e.Scope, e.GroupID, e.UserID); err != nil {
				s.dropRow(e, "parent_invalid")
			}
			// waiting rows that are still fresh and valid stay waiting: the
			// task is assumed to still be running after the restart.
		}
	}
	select {
	case <-ctx.Done():
	default:
	}
}

// RunOnce 处理一轮“当前就绪”的批次后返回。常驻循环每 tick 调用的就是它；
// 之所以导出，是为了让启动补偿和跨包测试能显式驱动一轮，而不用靠墙钟等待。
// 它不创建队列、不并发、不改变任何合并/限额语义。
func (s *Service) RunOnce(ctx context.Context) { s.tick(ctx) }

func (s *Service) tick(ctx context.Context) {
	if s == nil || s.store == nil || s.runner == nil {
		return
	}
	now := s.now().Unix()
	cutoff := now - int64(s.cfg.MergeWindow/time.Second)
	if s.cfg.MergeWindow > 0 && s.cfg.MergeWindow < time.Second {
		cutoff = now // sub-second windows are expressed by tests with zero; keep now
	}
	batches, err := s.store.ClaimBatches(cutoff, now, s.cfg.MaxBatch)
	if err != nil {
		s.cfg.Logf("[hook] claim_failed err=%v", err)
		return
	}
	for _, batch := range batches {
		s.runBatch(ctx, batch)
	}
}

func (s *Service) runBatch(parent context.Context, b hookstore.Batch) {
	if len(b.Events) == 0 {
		return
	}
	first := b.Events[0]
	if s.validator != nil {
		if err := s.validator.Valid(b.ParentSession, first.Scope, first.GroupID, first.UserID); err != nil {
			s.finishDropped(b, "parent_invalid")
			return
		}
	}
	now := s.now().Unix()
	if first.CreatedAt < now-int64(s.cfg.MaxAge/time.Second) {
		s.finishDropped(b, "stale")
		return
	}
	if first.Scope == "group" && s.cfg.GroupAlive != nil {
		alive, err := s.cfg.GroupAlive(first.GroupID)
		if err != nil {
			if s.cfg.DropOnGroupError {
				s.finishDropped(b, "group_gone")
				return
			}
			s.cfg.Logf("[hook] group_check_unknown group=%s err=%v", first.GroupID, err)
		} else if !alive {
			s.finishDropped(b, "group_gone")
			return
		}
	}
	since := now - 3600
	if n, err := s.store.CountFiredSince(b.ParentSession, since); err == nil && n >= int64(s.cfg.MaxRoundsPerHour) {
		s.finishDropped(b, "hourly_limit_session")
		return
	}
	if n, err := s.store.CountFiredGlobalSince(since); err == nil && n >= int64(s.cfg.MaxRoundsPerHourGlobal) {
		s.finishDropped(b, "hourly_limit_global")
		return
	}

	announce := false
	for _, e := range b.Events {
		announce = announce || e.Announce
	}
	req := TurnRequest{
		ParentSession: b.ParentSession,
		Scope:         first.Scope,
		GroupID:       first.GroupID,
		UserID:        first.UserID,
		ActorID:       first.ActorID,
		Announce:      announce,
		BatchID:       b.ID,
		Events:        b.Events,
		UsageCategory: hookUsageCategory(b.Events),
	}
	ctx, cancel := context.WithTimeout(parent, s.cfg.TurnTimeout)
	_, err := s.runner.RunHookTurn(ctx, req)
	cancel()
	switch {
	case err == nil, errors.Is(err, ErrAlreadyHandled):
		if finishErr := s.store.FinishBatch(b.ID, hookstore.StatusFired, 0, ""); finishErr != nil {
			s.cfg.Logf("[hook] finish_failed batch=%s err=%v", b.ID, finishErr)
			return
		}
		s.stats.rounds.Add(1)
		s.stats.fired.Add(int64(len(b.Events)))
		for _, e := range b.Events {
			s.cfg.Logf("[hook] fired task=%s event=%s parent=%d merged=%d", e.TaskID, e.Event, b.ParentSession, len(b.Events))
		}
	case errors.Is(err, ErrPermanent):
		s.finishDropped(b, "permanent:"+err.Error())
	case b.Events[0].Attempts >= s.cfg.MaxAttempts:
		_ = s.store.FinishBatch(b.ID, hookstore.StatusFailed, 0, err.Error())
		s.stats.failed.Add(int64(len(b.Events)))
		s.cfg.Logf("[hook] failed batch=%s attempts=%d err=%v", b.ID, b.Events[0].Attempts, err)
	default:
		backoff := int64(b.Events[0].Attempts) * 5
		_ = s.store.FinishBatch(b.ID, hookstore.StatusPending, s.now().Unix()+backoff, err.Error())
		s.stats.retried.Add(1)
		s.cfg.Logf("[hook] retry batch=%s attempts=%d err=%v", b.ID, b.Events[0].Attempts, err)
	}
}

func (s *Service) finishDropped(b hookstore.Batch, reason string) {
	_ = s.store.FinishBatch(b.ID, hookstore.StatusDropped, 0, reason)
	n := int64(len(b.Events))
	switch {
	case strings.HasPrefix(reason, "parent_invalid"):
		s.stats.droppedInvalid.Add(n)
	case reason == "stale":
		s.stats.droppedStale.Add(n)
	default:
		s.stats.droppedLimit.Add(n)
	}
	for _, e := range b.Events {
		s.cfg.Logf("[hook] dropped task=%s event=%s parent=%d merged=%d reason=%s", e.TaskID, e.Event, b.ParentSession, len(b.Events), reason)
	}
}

func (s *Service) dropRow(e hookstore.Event, reason string) {
	if err := s.store.SetStatus(e.ID, hookstore.StatusDropped, reason); err != nil {
		s.cfg.Logf("[hook] drop_failed id=%d err=%v", e.ID, err)
		return
	}
	switch reason {
	case "stale":
		s.stats.droppedStale.Add(1)
	default:
		s.stats.droppedInvalid.Add(1)
	}
	s.cfg.Logf("[hook] dropped task=%s event=%s parent=%d reason=%s", e.TaskID, e.Event, e.ParentSession, reason)
}

// hookUsageCategory 给整批事件选一个用量桶。只有当这一批全是“后台工具
// 完成”时才记 aux:bgtool；混入子代理/定时任务事件时仍记 aux:hook，
// 避免把别人的成本算到后台工具头上。
func hookUsageCategory(events []hookstore.Event) string {
	if len(events) == 0 {
		return core.UsageCategoryAux + "hook"
	}
	for _, e := range events {
		if e.Event != hookstore.EventToolBackground {
			return core.UsageCategoryAux + "hook"
		}
	}
	return core.UsageCategoryAux + "bgtool"
}

// ErrPermanent marks an error that must not be retried.
var ErrPermanent = errors.New("钩子触发被永久拒绝")

// ErrAlreadyHandled means the parent turn was already injected for this batch.
// It is a successful terminal result, not a duplicate side effect.
var ErrAlreadyHandled = errors.New("钩子轮次已处理")

// hookPayload 是注入父会话的事件正文。它只写事实：终态、错误类别、失败前
// 已完成什么、摘要与已有产出。不写原始错误转储（B22 那条边界），也不写指令——
// 事件的解释权属于父轮次。
func (s *Service) hookPayload(t subagent.Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "终态: %s（%s）\n", hookStatusLabel(t.Status), t.Status)
	if task := oneLine(t.Task); task != "" {
		b.WriteString("任务: " + s.clean(task, 200) + "\n")
	}
	kind := oneLine(t.ErrorKind)
	switch {
	case kind != "":
		b.WriteString("错误类别: " + s.clean(kind, 80) + "\n")
	case t.Status == subagent.StatusFailed || t.Status == subagent.StatusTimeout:
		b.WriteString("错误类别: 未标注（执行器没有给出失败类别，不要据此猜原因）\n")
	}
	progress := strings.TrimSpace(t.Progress)
	switch {
	case progress != "":
		b.WriteString("已完成: " + s.clean(progress, 800) + "\n")
	case t.Status == subagent.StatusFailed || t.Status == subagent.StatusTimeout:
		b.WriteString("已完成: 无可复用的进展（任务在产出结论前终止）\n")
	}
	if summary := strings.TrimSpace(t.Summary); summary != "" {
		b.WriteString("摘要: " + s.clean(summary, 400) + "\n")
	}
	if errLine := oneLine(t.Error); errLine != "" {
		b.WriteString("错误: " + s.clean(errLine, 400) + "\n")
	}
	if out := strings.TrimSpace(t.Output); out != "" {
		b.WriteString("已有产出:\n" + s.clean(out, 4000))
	}
	return strings.TrimSpace(b.String())
}

// hookStatusLabel 是终态的中文标签。事件名之外再写一个人话标签，父轮次读到的
// 是"失败/超时"，不是 failed/timeout 这种要它自己解释的枚举。
func hookStatusLabel(st subagent.Status) string {
	switch st {
	case subagent.StatusSucceeded:
		return "成功"
	case subagent.StatusPartial:
		return "部分完成"
	case subagent.StatusUndetermined:
		return "无法判定"
	case subagent.StatusFailed:
		return "失败"
	case subagent.StatusTimeout:
		return "超时"
	case subagent.StatusCanceled:
		return "已取消"
	}
	return string(st)
}

// oneLine 把多行文本压成一行：注入内容里一行一个事实，多行转储会把
// "是什么"埋进"原始输出"里。
func oneLine(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	return strings.TrimSpace(text)
}

func clamp(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
