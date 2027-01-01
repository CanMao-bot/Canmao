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
	"gobot/store/session"
)

// progressKey 在 runAgent 的 context 中携带本轮播报器。
type progressKey struct{}

// progressHistoryMark 是写回会话历史的播报前缀。模型下一轮据此知道这是
// 自己已经播给用户看过的进度(用户已经看到什么), 不是用户发言, 也不是最终结论。
const progressHistoryMark = "[已播报给用户] "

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
	mu     sync.Mutex
	sendMu sync.Mutex // 串行化真正发送，保证 seq 请求按生成顺序发出
	send   func(context.Context, string) error
	runCtx context.Context
	group  bool
	after  time.Duration
	// throttle/max/groupMax 是发送配额；配额在入队时判定，语义是“不发”，
	// 不是“攒着晚点发”。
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

	// 发送队列：Note/ToolStarted/ToolFinished 只入队，worker 独立发送。
	// pending 同时用于 Stop/waitIdle 等待“已接受的消息真的发完”。
	queue       []progressItem
	pending     int
	workerOnce  sync.Once
	workerDone  chan struct{}
	workerAlive bool
	workCond    *sync.Cond
	idleCond    *sync.Cond

	// record 把“真正发出去”的播报写回本轮会话历史; nil 表示不落历史。
	record func(string) error
}

type progressItem struct {
	ctx  context.Context
	text string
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
	// 钩子轮次默认不往群里说话，进度播报也必须一起静默。
	if active, _ := ctx.Value(hookTurnKey{}).(bool); active {
		return ctx, nil
	}
	// 自动插话唤醒轮也不往群里发进度播报；最终是否发言由插话调度器统一裁决。
	if active, _ := ctx.Value(interjectionTurnKey{}).(bool); active {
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
	// 本轮会话 id 从 run 取: 播报要写回模型下一轮真正读到的那份历史。
	if s.session != nil {
		if run, ok := ctx.Value(runContextKey{}).(*session.Run); ok && run != nil && run.SessionID > 0 {
			sessionID := run.SessionID
			tracker.record = func(text string) error {
				return s.session.Append(sessionID, []session.Message{{
					Role:    "assistant",
					Content: progressHistoryMark + text,
					Time:    time.Now().Unix(),
				}}, 0)
			}
		}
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
		p.ensureCondsLocked()
		p.stopped = true
		started := p.workerAlive
		p.workCond.Broadcast()
		p.mu.Unlock()
		if p.stopCh != nil {
			close(p.stopCh)
		}
		// worker 会先把已接受的消息发完再退出；这样 Stop 返回后不会再有人
		// 往历史里追加，发送条数与历史条数仍然一致。
		if started {
			<-p.workerDone
		}
		// 直接调用 emit 的路径（测试/兼容）没有 worker，也要等它发完。
		p.mu.Lock()
		for p.pending > 0 {
			p.idleCond.Wait()
		}
		p.mu.Unlock()
		p.sendMu.Lock()
		p.sendMu.Unlock()
	})
}

// ensureCondsLocked 为字面量构造的 tracker（测试）补上条件变量。
func (p *progressTracker) ensureCondsLocked() {
	if p.workCond == nil {
		p.workCond = sync.NewCond(&p.mu)
	}
	if p.idleCond == nil {
		p.idleCond = sync.NewCond(&p.mu)
	}
}

// startWorkerLocked 在首次入队时启动发送 worker。worker 不知道模型循环，
// 只负责按队列顺序发送；sendMu 仍然保证 msg_seq 的发送顺序。
func (p *progressTracker) startWorkerLocked() {
	if p.workerAlive {
		return
	}
	p.ensureCondsLocked()
	p.workerAlive = true
	p.workerDone = make(chan struct{})
	go p.workerLoop()
}

func (p *progressTracker) workerLoop() {
	for {
		p.mu.Lock()
		for len(p.queue) == 0 && !p.stopped {
			p.workCond.Wait()
		}
		if len(p.queue) == 0 && p.stopped {
			p.mu.Unlock()
			close(p.workerDone)
			return
		}
		item := p.queue[0]
		p.queue = p.queue[1:]
		p.mu.Unlock()
		p.deliver(item.ctx, item.text)
	}
}

// deliver 真正发送一条已接受的消息，并在成功后写历史。
// 发送失败只记日志：配额已在入队时扣过，不能因为网络失败偷偷重试。
func (p *progressTracker) deliver(ctx context.Context, text string) error {
	p.sendMu.Lock()
	err := p.send(ctx, text)
	if err == nil {
		// 发送成功才落历史: 被闸门拦掉的正文绝不进模型上下文。
		// 发送与写入同处 sendMu 临界区, 历史顺序与真实发送顺序一致。
		p.remember(text)
	}
	p.sendMu.Unlock()

	p.mu.Lock()
	if p.pending > 0 {
		p.pending--
	}
	if p.idleCond != nil {
		p.idleCond.Broadcast()
	}
	p.mu.Unlock()
	if err != nil {
		log.Printf("[ai] progress_delivery_failed: %v", err)
	}
	return err
}

// waitIdle 等待所有已接受的消息发完。供测试与 Stop 使用；
// 模型循环本身永远不调用它。
func (p *progressTracker) waitIdle() {
	p.mu.Lock()
	p.ensureCondsLocked()
	for p.pending > 0 {
		p.idleCond.Wait()
	}
	p.mu.Unlock()
	p.sendMu.Lock()
	p.sendMu.Unlock()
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
	p.enqueue(runCtx, fmt.Sprintf("【进度】已进行 %s，%s", progressElapsed(elapsed), activity), false)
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
		p.enqueue(ctx, "【进度】"+activity, false)
	}
	if countDue {
		p.enqueue(ctx, fmt.Sprintf("【进度】本轮已完成 %d 次工具调用（预算 %d），继续执行中", tools, p.toolBudget), false)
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
		p.enqueue(ctx, fmt.Sprintf("【进度】%s%s", humanToolLabel(name), kind), true)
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
	if p.enqueue(ctx, text, false) {
		return true, "已播报进度"
	}
	if p.group {
		return false, "本轮群聊播报配额已用完，未发送"
	}
	return false, "本轮播报已达上限或仍在节流窗口内，未发送"
}

// enqueue 是生产路径：只做黑名单与配额判定，然后把正文交给 worker。
// 它绝不调用网络，因此不会阻塞模型循环。返回 true 表示“已接受发送”，
// 不代表网络已经成功。
func (p *progressTracker) enqueue(ctx context.Context, text string, critical bool) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	// 最后一道闸: 模板或模型补话一旦把工具名/状态串带进来, 宁可这条不播,
	// 也不把内部执行日志发到群里。
	if progressTextLeaks(text) {
		log.Printf("[ai] progress_suppressed reason=leak")
		return false
	}
	p.mu.Lock()
	if !p.acceptLocked(text, critical) {
		p.mu.Unlock()
		return false
	}
	p.startWorkerLocked()
	p.queue = append(p.queue, progressItem{ctx: ctx, text: text})
	p.workCond.Signal()
	p.mu.Unlock()
	return true
}

// enqueueRaw 把模型正文类消息也送进同一个发送 worker：不做进度配额，
// 但走同一把 sendMu，保证与进度播报之间的 msg_seq 发送顺序。
func (p *progressTracker) enqueueRaw(ctx context.Context, text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return false
	}
	p.pending++
	p.startWorkerLocked()
	p.queue = append(p.queue, progressItem{ctx: ctx, text: text})
	p.workCond.Signal()
	p.mu.Unlock()
	return true
}

// acceptLocked 做配额/节流判定并占一个待发送名额。调用方必须持有 p.mu。
func (p *progressTracker) acceptLocked(text string, critical bool) bool {
	if p.stopped {
		log.Printf("[ai] progress_suppressed reason=stopped")
		return false
	}
	now := p.now()
	limit := p.max
	if !critical && p.group && p.groupMax < limit {
		limit = p.groupMax
	}
	if p.count >= limit {
		log.Printf("[ai] progress_suppressed reason=quota")
		return false
	}
	if !critical && !p.lastAt.IsZero() && now.Sub(p.lastAt) < p.throttle {
		log.Printf("[ai] progress_suppressed reason=throttle")
		return false
	}
	p.count++
	p.lastAt = now
	p.pending++
	return true
}

// emit 是同步路径：配额判定 + 立即发送。生产代码不再调用它，
// 但保留给直接构造 tracker 的测试与兼容调用方。
func (p *progressTracker) emit(ctx context.Context, text string, critical bool) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	if progressTextLeaks(text) {
		log.Printf("[ai] progress_suppressed reason=leak")
		return false
	}
	p.mu.Lock()
	accepted := p.acceptLocked(text, critical)
	p.mu.Unlock()
	if !accepted {
		return false
	}
	return p.deliver(ctx, text) == nil
}

// remember 把已发出的播报写回本轮会话历史。record 为 nil(没有会话或没有
// run) 时什么也不做。
func (p *progressTracker) remember(text string) {
	if p.record == nil {
		return
	}
	if err := p.record(text); err != nil {
		log.Printf("[ai] progress_history_write_failed: %v", err)
	}
}

func isSlowTool(name string, args map[string]interface{}) bool {
	switch name {
	case "run_command", "opencode_task", "browser", "desktop_screenshot":
		return true
	}
	return strings.Contains(strings.ToLower(name), "build")
}

// humanToolLabel 把工具标识翻成用户能读懂的动作名。播报正文里绝不能出现
// qq_send_message / run_command 这类下划线标识符: 那是实现细节, 不是人话。
func humanToolLabel(name string) string {
	switch name {
	case "run_command":
		return "命令"
	case "opencode_task":
		return "代码任务"
	case "browser":
		return "网页浏览"
	case "desktop_screenshot":
		return "桌面截图"
	case "qq_send_message":
		return "消息"
	case "send_file":
		return "文件"
	case "progress_note":
		return "进度"
	default:
		return "任务"
	}
}

func describeToolActivity(name string, args map[string]interface{}) string {
	switch name {
	case "run_command":
		cmd := safeProgressArg(strArg(args, "command"))
		if cmd == "" {
			cmd = "系统命令"
		}
		return fmt.Sprintf("正在运行命令：%s（预计 %s）", cmd, estimateCommand(strArg(args, "command")))
	case "opencode_task":
		task := safeProgressArg(firstArg(args, "task", "prompt", "description"))
		if task == "" {
			task = "代码任务"
		}
		return fmt.Sprintf("正在处理代码任务：%s（预计 1~5 分钟）", task)
	case "browser":
		action := safeProgressArg(strArg(args, "action"))
		if action == "" {
			action = "open"
		}
		url := safeProgressArg(strArg(args, "url"))
		if url != "" {
			return fmt.Sprintf("正在浏览网页：%s %s（预计 10~30 秒）", action, url)
		}
		return fmt.Sprintf("正在浏览网页：%s（预计 10~30 秒）", action)
	case "desktop_screenshot":
		return "正在截取桌面（预计几秒到十几秒）"
	default:
		return fmt.Sprintf("正在处理任务（预计 %s）", estimateTool(name))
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

// 播报正文的黑名单。这里是「机器拦截」，不是注释里的约定:
// 任何一条要发出去的文字, 只要命中下面任一模式就不发。
var (
	// qq_send_message / get_chat_history / run_command 这类下划线工具标识。
	// 只匹配全小写, 避免把 TestFoo_Bar 这种正常参数误判成工具名。
	progressToolName = regexp.MustCompile(`\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b`)
	// 执行状态串: succeeded / failed / pending / running / rejected / ok。
	progressStatusWord = regexp.MustCompile(`(?i)\b(succeeded|failed|failure|pending|running|rejected|cancelled|canceled|ok)\b`)
	// 自指空转: 说「消息已发送」等于没说, 而且暴露了工具执行日志。
	progressSelfTalk = regexp.MustCompile(`消息已发送|正在发送|发送成功|已回复|回复成功|操作成功|发送失败`)
	// 退出码/错误码不是人话。
	progressExitCode = regexp.MustCompile(`(?i)(exit\s*(status|code)|退出码|错误码)\s*[:=]?\s*\d+`)
)

// progressTextLeaks 报告一段准备播报的正文是否混入了工具日志。
func progressTextLeaks(text string) bool {
	return progressToolName.MatchString(text) ||
		progressStatusWord.MatchString(text) ||
		progressSelfTalk.MatchString(text) ||
		progressExitCode.MatchString(text)
}

// 执行记录的两类行: 标题行与 "工具名 [状态]: 结果"。
var (
	progressTraceHeader = regexp.MustCompile(`^\[本轮工具执行记录\]$`)
	progressTraceLine   = regexp.MustCompile(`(?i)^\S+\s+\[(succeeded|failed|pending|running|rejected|cancelled|canceled|ok)\]\s*[:：]`)
)

// stripToolLogLines 从准备发给用户的正文里剔除工具执行记录行。
// 这是发送边界的兜底: 即使上游某处又拼进了 trace, 用户也看不到工具名和状态串。
// 混合正文只删日志行, 保留人话; 如果删完什么都不剩, 调用方应整条不发送。
func stripToolLogLines(text string) string {
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if progressTraceHeader.MatchString(trimmed) || progressTraceLine.MatchString(trimmed) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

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
	// 模型可能把工具结果原样抄回来("qq_send_message [succeeded]: 消息已发送")。
	// 这种补话整条丢弃, 不做局部替换——半句工具日志仍然是工具日志。
	if progressTextLeaks(note) {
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
	// 只播报“哪一类失败”, 不播报原始错误文本: 原始文本里可能带工具名、
	// exit status、文件路径或平台字段名, 都不是该进群的人话。
	switch {
	case strings.Contains(first, "AI 安全审核拒绝"):
		return "被安全审核拒绝"
	case strings.Contains(first, "操作被拒绝"):
		return "被拒绝，未执行"
	case strings.Contains(first, "操作已取消"):
		return "被取消，未执行"
	case strings.Contains(first, "无权执行工具"):
		return "被权限校验拦下"
	case strings.Contains(first, "工具参数无效"):
		return "参数无效"
	case strings.Contains(first, "审批出错"):
		return "审批异常"
	case strings.Contains(first, "请求已取消"):
		return "执行被中断"
	case strings.Contains(first, "工具执行中断"):
		return "执行被中断，结果可能已产生"
	case strings.Contains(first, "工具执行异常"):
		return "执行异常，已隔离"
	case strings.Contains(first, "工具执行失败"):
		return "执行失败"
	default:
		return ""
	}
}

// toolFailureKind 把执行器返回的失败前缀翻译成一条可播报的事实。
// 只用于进度提示，不改变执行结果本身。
