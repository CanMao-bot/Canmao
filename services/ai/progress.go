package ai

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"gobot/core"
)

// progressKey 在 runAgent 的 context 中携带本轮播报器。
type progressKey struct{}

const (
	// 单 turn 工具调用数超过该值时播一次“已完成 n 次”的进度。
	progressToolCountThreshold = 4
	// 模型主动补充的一句话上限。
	progressNoteMaxRunes = 40
	// 播报摘要里最多展示的参数长度。
	progressArgMaxRunes = 60
)

// progressTracker 负责长任务的中间播报。所有播报都走 sendQQMessage，
// 由适配层复用同一条入站消息的 msg_id 与递增 msg_seq；这里不碰登录、
// 不另起会话，也不重置序号。
type progressTracker struct {
	mu       sync.Mutex
	sendMu   sync.Mutex // 串行化真正发送，保证 seq 请求按生成顺序发出
	send     func(context.Context, string) error
	runCtx   context.Context
	group    bool
	after    time.Duration
	throttle time.Duration
	max      int
	groupMax int
	started  time.Time
	now      func() time.Time

	count         int
	lastAt        time.Time
	activity      string
	tools         int
	toolBudget    int
	countNotified bool
	stopOnce      sync.Once
	stopCh        chan struct{}
	stopped       bool
}

func progressFrom(ctx context.Context) *progressTracker {
	tracker, _ := ctx.Value(progressKey{}).(*progressTracker)
	return tracker
}

// startProgress 为本轮创建播报器并启动后台计时器。计时器是兜底：
// 工具耗时只有跑到一半才知道，不能等跑完再补播。
func (s *Service) startProgress(ctx context.Context, ev *core.Event) (context.Context, *progressTracker) {
	if s == nil || s.cfg == nil || !core.FeatureOn(s.cfg.Progress.Enabled) || ev == nil || ev.UserID == "" {
		return ctx, nil
	}
	target, err := qqMessageTargetFor(ev, nil)
	if err != nil {
		return ctx, nil
	}
	cfg := s.cfg.Progress
	tracker := &progressTracker{
		send: func(sendCtx context.Context, text string) error {
			_, err := s.sendQQMessage(sendCtx, target, text)
			return err
		},
		runCtx:     ctx,
		group:      ev.IsGroup(),
		after:      time.Duration(cfg.AfterSeconds) * time.Second,
		throttle:   time.Duration(cfg.ThrottleSeconds) * time.Second,
		max:        cfg.MaxPerTurn,
		groupMax:   cfg.GroupMaxPerTurn,
		started:    time.Now(),
		now:        time.Now,
		toolBudget: maxInt(1, s.cfg.AI.MaxIterations) * 16,
		stopCh:     make(chan struct{}),
	}
	tracker.start()
	return context.WithValue(ctx, progressKey{}, tracker), tracker
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (p *progressTracker) start() {
	if p.after <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(p.after)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				p.timerTick()
			case <-p.stopCh:
				return
			}
		}
	}()
}

func (p *progressTracker) Stop() {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.stopped = true
		p.mu.Unlock()
		close(p.stopCh)
	})
}

func (p *progressTracker) timerTick() {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	activity := p.activity
	if activity == "" {
		activity = "正在处理"
	}
	elapsed := p.now().Sub(p.started)
	runCtx := p.runCtx
	p.mu.Unlock()
	if runCtx == nil {
		runCtx = context.Background()
	}
	p.emit(runCtx, fmt.Sprintf("【进度】已进行 %s，%s", progressElapsed(elapsed), activity), false)
}

// ToolStarted 在工具真正执行前调用。慢工具启动即播，避免等 8 秒。
func (p *progressTracker) ToolStarted(ctx context.Context, name string, args map[string]interface{}) {
	p.mu.Lock()
	p.tools++
	tools := p.tools
	activity := describeToolActivity(name, args)
	p.activity = activity
	countDue := !p.countNotified && tools > progressToolCountThreshold
	if countDue {
		p.countNotified = true
	}
	p.mu.Unlock()

	if isSlowTool(name, args) {
		p.emit(ctx, "【进度】"+activity, false)
	}
	if countDue {
		p.emit(ctx, fmt.Sprintf("【进度】本轮已完成 %d 次工具调用（预算 %d），继续执行中", tools, p.toolBudget), false)
	}
}

// ToolFinished 在工具返回后调用。失败、超时、审批拒绝必须播报。
func (p *progressTracker) ToolFinished(ctx context.Context, name, result string) {
	kind := toolFailureKind(result)
	p.mu.Lock()
	if kind == "" {
		p.activity = "正在整理执行结果"
	}
	p.mu.Unlock()
	if kind != "" {
		p.emit(ctx, fmt.Sprintf("【进度】%s %s", name, kind), true)
	}
}

// Note 是 progress_note 工具的实现：程序补事实，模型只能补一句短话。
func (p *progressTracker) Note(ctx context.Context, note string) (bool, string) {
	note = sanitizeProgressNote(note)
	if note == "" {
		return false, "播报内容为空或只有空转词，未发送"
	}
	elapsed := p.now().Sub(p.started)
	text := fmt.Sprintf("【进度】已进行 %s · %s", progressElapsed(elapsed), note)
	if p.emit(ctx, text, false) {
		return true, "已播报进度"
	}
	if p.group {
		return false, "本轮群聊播报配额已用完，未发送"
	}
	return false, "本轮播报已达上限或仍在节流窗口内，未发送"
}

func (p *progressTracker) emit(ctx context.Context, text string, critical bool) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return false
	}
	now := p.now()
	limit := p.max
	if !critical && p.group && p.groupMax < limit {
		limit = p.groupMax
	}
	if p.count >= limit {
		p.mu.Unlock()
		return false
	}
	if !critical && !p.lastAt.IsZero() && now.Sub(p.lastAt) < p.throttle {
		p.mu.Unlock()
		return false
	}
	p.count++
	p.lastAt = now
	p.mu.Unlock()

	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	if err := p.send(ctx, text); err != nil {
		log.Printf("[ai] progress_delivery_failed: %v", err)
		return false
	}
	return true
}

func isSlowTool(name string, args map[string]interface{}) bool {
	switch name {
	case "run_command", "opencode_task", "browser", "desktop_screenshot":
		return true
	}
	return strings.Contains(strings.ToLower(name), "build")
}

func describeToolActivity(name string, args map[string]interface{}) string {
	switch name {
	case "run_command":
		cmd := safeProgressArg(strArg(args, "command"))
		if cmd == "" {
			cmd = "系统命令"
		}
		return fmt.Sprintf("正在执行 run_command：%s（预计 %s）", cmd, estimateCommand(strArg(args, "command")))
	case "opencode_task":
		task := safeProgressArg(firstArg(args, "task", "prompt", "description"))
		if task == "" {
			task = "代码任务"
		}
		return fmt.Sprintf("正在执行 opencode_task：%s（预计 1~5 分钟）", task)
	case "browser":
		action := safeProgressArg(strArg(args, "action"))
		if action == "" {
			action = "open"
		}
		url := safeProgressArg(strArg(args, "url"))
		if url != "" {
			return fmt.Sprintf("正在使用 browser：%s %s（预计 10~30 秒）", action, url)
		}
		return fmt.Sprintf("正在使用 browser：%s（预计 10~30 秒）", action)
	case "desktop_screenshot":
		return "正在截取桌面（预计几秒到十几秒）"
	default:
		return fmt.Sprintf("正在执行 %s（预计 %s）", name, estimateTool(name))
	}
}

func firstArg(args map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if value := strArg(args, key); value != "" {
			return value
		}
	}
	return ""
}

func estimateTool(name string) string {
	switch name {
	case "opencode_task":
		return "1~5 分钟"
	case "browser", "desktop_screenshot":
		return "10~30 秒"
	default:
		return "几十秒"
	}
}

func estimateCommand(command string) string {
	lower := strings.ToLower(command)
	switch {
	case strings.Contains(lower, "go test"), strings.Contains(lower, "go build"),
		strings.Contains(lower, "npm "), strings.Contains(lower, "yarn "),
		strings.Contains(lower, "pnpm "), strings.Contains(lower, "cargo "),
		strings.Contains(lower, "pytest"), strings.Contains(lower, "make"):
		return "1~3 分钟"
	case strings.Contains(lower, "git "), strings.Contains(lower, "rg "),
		strings.Contains(lower, "grep"), strings.Contains(lower, "dir"),
		strings.Contains(lower, "ls "):
		return "几秒"
	default:
		return "几十秒"
	}
}

func progressElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%d 秒", int(d.Round(time.Second).Seconds()))
	}
	return fmt.Sprintf("%d 分 %d 秒", int(d/time.Minute), int((d%time.Minute)/time.Second))
}

var secretInProgress = regexp.MustCompile(`(?i)(sk-[a-z0-9_-]{8,}|bearer\s+\S+|(?:token|password|passwd|secret|api[_-]?key)\s*[=:]\s*\S+)`)

// safeProgressArg 只展示适合公开的参数摘要。命令/任务里可能有凭据，
// 一旦命中疑似密钥就整体隐藏，宁可少说一句也不泄露。
func safeProgressArg(value string) string {
	value = oneLine(value)
	if value == "" {
		return ""
	}
	if secretInProgress.MatchString(value) {
		return "（参数含疑似凭据，已隐藏）"
	}
	return cutRunes(value, progressArgMaxRunes)
}

func oneLine(value string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
}

var progressEmptyTalk = []string{"稍等", "稍候", "请稍候", "马上", "应该很快", "很快就", "快了", "请等待", "正在处理中"}

// sanitizeProgressNote 截断模型补话并剔除空转词。这里不是“尽量提醒”，
// 而是直接从要发出去的正文里删掉，避免“显得在干活”的空话进群。
func sanitizeProgressNote(note string) string {
	note = oneLine(note)
	if note == "" {
		return ""
	}
	// 按句子切分，整句含空转词就丢掉；剩余部分仍要说事实。
	parts := strings.FieldsFunc(note, func(r rune) bool {
		return r == '。' || r == '！' || r == '？' || r == ';' || r == '；'
	})
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || containsEmptyTalk(part) {
			continue
		}
		kept = append(kept, part)
	}
	note = strings.Join(kept, "；")
	note = strings.Trim(note, "，,、；; ")
	if note == "" {
		return ""
	}
	return cutRunes(note, progressNoteMaxRunes)
}

func containsEmptyTalk(text string) bool {
	lower := strings.ToLower(text)
	for _, word := range progressEmptyTalk {
		if strings.Contains(lower, strings.ToLower(word)) {
			return true
		}
	}
	return false
}

// cutRunes 是严格按字符数的截断，不追加“已截断”尾巴；
// 进度播报的字数上限必须包含全部可见字符。
func cutRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// toolFailureKind 把执行器返回的失败前缀翻译成一条可播报的事实。
// 只用于进度提示，不改变执行结果本身。
func toolFailureKind(result string) string {
	first := result
	if idx := strings.IndexByte(first, '\n'); idx >= 0 {
		first = first[:idx]
	}
	first = strings.TrimSpace(first)
	if first == "" {
		return ""
	}
	switch {
	case strings.Contains(first, "AI 安全审核拒绝"):
		return "被安全审核拒绝：" + cutRunes(strings.TrimSpace(strings.TrimPrefix(first, "AI 安全审核拒绝执行命令:")), 80)
	case strings.Contains(first, "操作被拒绝"):
		return "被拒绝，未执行：" + cutRunes(strings.TrimSpace(strings.TrimPrefix(first, "操作被拒绝:")), 80)
	case strings.Contains(first, "操作已取消"):
		return "被取消，未执行：" + cutRunes(strings.TrimSpace(strings.TrimPrefix(first, "操作已取消:")), 80)
	case strings.Contains(first, "无权执行工具"):
		return "被权限校验拦下：" + cutRunes(strings.TrimSpace(strings.TrimPrefix(first, "无权执行工具:")), 80)
	case strings.Contains(first, "工具参数无效"):
		return "参数无效：" + cutRunes(strings.TrimSpace(strings.TrimPrefix(first, "工具参数无效:")), 80)
	case strings.Contains(first, "审批出错"):
		return "审批异常：" + cutRunes(strings.TrimSpace(strings.TrimPrefix(first, "审批出错:")), 80)
	case strings.Contains(first, "请求已取消"):
		return "执行被中断：请求已取消"
	case strings.Contains(first, "工具执行中断"):
		return "执行被中断，结果可能已产生"
	case strings.Contains(first, "工具执行异常"):
		return "执行异常，已隔离"
	case strings.Contains(first, "工具执行失败"):
		msg := strings.TrimSpace(strings.TrimPrefix(first, "工具执行失败:"))
		if msg == "" {
			msg = "未知错误"
		}
		return "执行失败：" + cutRunes(msg, 80)
	default:
		return ""
	}
}

// toolFailureKind 把执行器返回的失败前缀翻译成一条可播报的事实。
// 只用于进度提示，不改变执行结果本身。
