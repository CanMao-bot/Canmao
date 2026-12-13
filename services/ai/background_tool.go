package ai

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gobot/core"
	"gobot/store/hooks"
	"gobot/store/session"
)

// 自动后台化的三个默认值。阈值走 ai.tool_background_seconds（默认 20 秒，
// 负数=关闭），并发槽走 ai.tool_background_max（默认 4）。
const (
	defaultToolBackgroundSeconds = 20
	defaultToolBackgroundMax     = 4
	toolBackgroundRetain         = 30 * time.Minute
	toolBackgroundMaxEntries     = 64
	// backgroundResultMark 是写回会话历史的前缀。模型下一轮据此知道这是
	// 程序记录的后台结果，不是用户发言，也不是它自己说过的话。
	backgroundResultMark = "[后台工具结果·程序记录] "
)

// backgroundableTools 是允许自动转后台的工具集合。刻意只列真正会长时间
// 占住模型循环、且结果可以延后交付的工具；其余工具保持完全同步。
// run_command 是任务书点名的最小集合（真机 elapsed_ms=61238/67914）。
var backgroundableTools = map[string]bool{
	"run_command": true,
}

type toolExecOutcome struct {
	result string
	err    error
}

// backgroundToolTask 是一次已转入后台的工具调用快照。
// 该结构体会被快照复制给查询工具，因此不能内嵌 sync.Mutex/Once。
type backgroundToolTask struct {
	id       string
	tool     string
	argsNote string // 仅供查询工具展示，落库/入历史前都会脱敏
	status   string // running / succeeded / failed / canceled / timeout
	result   string
	errText  string
	// exitCode 是子进程退出码（"0"/"1"…）；工具没给出退出码时留空，
	// 由展示层写“未知”，绝不默认猜 0。
	exitCode string

	startedAt  time.Time
	finishedAt time.Time

	sessionID int64
	stepID    int64
	scope     string
	groupID   string
	userID    string
	actorID   string
	inHook    bool

	done chan struct{}
}

func (t *backgroundToolTask) elapsed() time.Duration {
	end := t.finishedAt
	if end.IsZero() {
		end = time.Now()
	}
	return end.Sub(t.startedAt)
}

// toolBackgroundManager 管理自动转后台的工具调用。它只做三件事：
// 有界并发、可查询的终态、结果回投；不参与审批，也不改工具本身的行为。
type toolBackgroundManager struct {
	mu    sync.Mutex
	tasks map[string]*backgroundToolTask
	order []string
	slots chan struct{}
	max   int
	seq   atomic.Int64
	now   func() time.Time
}

func newToolBackgroundManager(max int) *toolBackgroundManager {
	if max <= 0 {
		max = defaultToolBackgroundMax
	}
	return &toolBackgroundManager{
		tasks: map[string]*backgroundToolTask{},
		slots: make(chan struct{}, max),
		max:   max,
		now:   time.Now,
	}
}

// tryAdmit 尝试占用一个后台槽。拿不到时调用方必须保持同步等待：
// 宁可这一条长命令继续占着循环，也不让后台任务无界增长。
func (m *toolBackgroundManager) tryAdmit() bool {
	select {
	case m.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (m *toolBackgroundManager) release() {
	select {
	case <-m.slots:
	default:
	}
}

type backgroundTaskSpec struct {
	Tool      string
	ArgsNote  string
	SessionID int64
	StepID    int64
	Scope     string
	GroupID   string
	UserID    string
	ActorID   string
	InHook    bool
}

func (m *toolBackgroundManager) register(spec backgroundTaskSpec) *backgroundToolTask {
	now := m.now()
	task := &backgroundToolTask{
		id:        fmt.Sprintf("bg-%d-%d", now.UnixNano(), m.seq.Add(1)),
		tool:      spec.Tool,
		argsNote:  spec.ArgsNote,
		status:    "running",
		startedAt: now,
		sessionID: spec.SessionID,
		stepID:    spec.StepID,
		scope:     spec.Scope,
		groupID:   spec.GroupID,
		userID:    spec.UserID,
		actorID:   spec.ActorID,
		inHook:    spec.InHook,
		done:      make(chan struct{}),
	}
	m.mu.Lock()
	m.pruneLocked(now)
	m.tasks[task.id] = task
	m.order = append(m.order, task.id)
	m.mu.Unlock()
	return task
}

// pruneLocked 清理过期终态，并保证 map 不会随进程运行无限增长。
// 只在运行中的任务之外淘汰最旧的记录。
func (m *toolBackgroundManager) pruneLocked(now time.Time) {
	if len(m.order) <= toolBackgroundMaxEntries {
		for _, id := range m.order {
			t := m.tasks[id]
			if t != nil && t.status != "running" && now.Sub(t.finishedAt) > toolBackgroundRetain {
				delete(m.tasks, id)
			}
		}
		return
	}
	kept := m.order[:0]
	for _, id := range m.order {
		t := m.tasks[id]
		if t == nil {
			continue
		}
		if t.status != "running" && now.Sub(t.finishedAt) > toolBackgroundRetain {
			delete(m.tasks, id)
			continue
		}
		if len(kept) < toolBackgroundMaxEntries || t.status == "running" {
			kept = append(kept, id)
			continue
		}
		delete(m.tasks, id)
	}
	m.order = kept
}

func (m *toolBackgroundManager) check(id string) (backgroundToolTask, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.tasks[id]
	if t == nil {
		return backgroundToolTask{}, false
	}
	return *t, true
}

func (m *toolBackgroundManager) list() []backgroundToolTask {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]backgroundToolTask, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		if t := m.tasks[m.order[i]]; t != nil {
			out = append(out, *t)
		}
	}
	return out
}

// runningCount 供停机日志使用。
func (m *toolBackgroundManager) runningCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, t := range m.tasks {
		if t.status == "running" {
			n++
		}
	}
	return n
}

// complete 记录终态并回投。cancel 是工具上下文自己的 cancel，必须在这里
// 由后台路径调用；否则工具会一直挂到超时。
func (m *toolBackgroundManager) complete(s *Service, task *backgroundToolTask, out toolExecOutcome, cancel context.CancelFunc) {
	if cancel != nil {
		cancel()
	}
	status := "succeeded"
	reason := ""
	switch {
	case out.err == nil:
		status = "succeeded"
	case errors.Is(out.err, context.DeadlineExceeded):
		status, reason = "timeout", "timeout"
	case errors.Is(out.err, context.Canceled):
		status, reason = "canceled", "canceled"
	default:
		status, reason = "failed", toolFailureReason(out.err)
	}

	result := redactForStore(out.result)
	if max := s.toolResultDisplayMax(); max > 0 && len([]rune(result)) > max {
		result = truncateRunes(result, max)
	}
	errText := ""
	if out.err != nil {
		errText = redactForStore(out.err.Error())
	}

	now := m.now()
	m.mu.Lock()
	task.status = status
	task.result = result
	task.errText = errText
	task.exitCode = backgroundExitCode(out)
	task.finishedAt = now
	m.release()
	m.mu.Unlock()

	log.Printf("[ai] tool_background_done id=%s name=%s elapsed_ms=%d status=%s reason=%s exit=%s",
		task.id, task.tool, task.elapsed().Milliseconds(), status, reason, exitLabel(task.exitCode))

	// 执行记录：把 executing/background 的 step 收尾成终态，重复调用保护
	// 才能在下一次拿回真实结果而不是“结果尚不确定”。
	if s != nil && s.session != nil && task.stepID > 0 {
		stepStatus := "succeeded"
		if status != "succeeded" {
			stepStatus = "failed"
		}
		stepResult := result
		if errText != "" {
			stepResult = toolFailurePrefix + errText + "\n已返回的部分结果:\n" + result
		}
		if err := s.session.UpdateStep(task.stepID, stepStatus, stepResult); err != nil {
			log.Printf("[ai] tool_background_step_update_failed id=%s err=%v", task.id, err)
		}
	}

	if s != nil {
		s.injectBackgroundToolResult(task)
	}
	close(task.done)
}

// injectBackgroundToolResult 把后台结果写回会话历史；配置了钩子服务时
// 额外排一个事件，让父会话跑一轮继续处理。两条路都失败必须留日志，
// 绝不静默丢弃。
func (s *Service) injectBackgroundToolResult(task *backgroundToolTask) {
	payload := formatBackgroundInjection(task)
	injected := false
	if task.sessionID > 0 && s.session != nil {
		err := s.session.Append(task.sessionID, []session.Message{{
			Role:    "system",
			Content: payload,
			Time:    time.Now().Unix(),
		}}, 0)
		if err != nil {
			log.Printf("[ai] tool_background_history_failed id=%s err=%v", task.id, err)
		} else {
			injected = true
		}
	}
	log.Printf("[ai] tool_background_inject id=%s session=%d history=%t", task.id, task.sessionID, injected)

	if s.hookSvc == nil || task.inHook || task.sessionID <= 0 {
		return
	}
	event := hooksEventForBackground(task)
	if err := s.hookSvc.Enqueue(event); err != nil {
		log.Printf("[ai] tool_background_hook_failed id=%s err=%v", task.id, err)
	}
}

// hooksEventForBackground 只为“继续处理”排一个事件；完整结果已经在历史里，
// 事件正文只提示模型去读历史，避免同一段输出出现两次。
//
// Announce 刻意保持 false：后台工具没有“允许主动发言”的声明入口，按 B19
// “未声明就不向群里说话”处理——群内仍会注入并跑一轮更新上下文，但出站
// 工具与最终回复都被 RunHookTurn 的既有过滤拦住；私聊不受 announce 影响，
// 完成后照常接着回复。要群里播报请用 spawn_subagent(announce=true)。
func hooksEventForBackground(task *backgroundToolTask) hooks.Event {
	return hooks.Event{
		ParentSession: task.sessionID,
		Scope:         task.scope,
		GroupID:       task.groupID,
		UserID:        task.userID,
		ActorID:       task.actorID,
		TaskID:        task.id,
		Event:         hooks.EventToolBackground,
		Announce:      false,
		Status:        hooks.StatusPending,
		PayloadRef:    "tool_background:" + task.id,
		Payload: fmt.Sprintf("后台任务 %s（%s）已结束，状态=%s，退出码=%s，耗时 %s。完整结果已作为系统记录写入本会话历史，请据此继续处理。",
			task.id, humanToolLabel(task.tool), backgroundStatusLabel(task.status), exitLabel(task.exitCode), task.elapsed().Round(time.Second)),
	}
}

func backgroundStatusLabel(status string) string {
	switch status {
	case "running":
		return "执行中"
	case "succeeded":
		return "完成"
	case "failed":
		return "失败"
	case "timeout":
		return "超时"
	case "canceled":
		return "已取消"
	}
	return status
}

// formatBackgroundInjection 生成写回会话历史的程序记录。它必须“可读且不撑爆
// 上下文”：命令、退出码、输出摘要（头+尾），而不是把整段原始输出灌进去。
// 完整输出仍留在后台任务里，模型需要细节时用 check_background_task 取。
func formatBackgroundInjection(task *backgroundToolTask) string {
	var b strings.Builder
	b.WriteString(backgroundResultMark)
	fmt.Fprintf(&b, "后台任务 %s（%s）%s（耗时 %s）", task.id, humanToolLabel(task.tool), backgroundStatusLabel(task.status), task.elapsed().Round(time.Second))
	if task.argsNote != "" {
		if cmd, ok := strings.CutPrefix(task.argsNote, "command="); ok {
			b.WriteString("\n命令: " + truncateRunes(redactForStore(cmd), 300))
		} else {
			b.WriteString("\n调用参数: " + truncateRunes(redactForStore(task.argsNote), 300))
		}
	}
	b.WriteString("\n退出码: " + exitLabel(task.exitCode))
	if task.errText != "" {
		b.WriteString("\n错误: " + truncateRunes(task.errText, 400))
	}
	if task.result != "" {
		b.WriteString("\n输出摘要:\n" + summarizeBackgroundOutput(task.result, 20, 15, 900, 600))
	} else if task.status == "succeeded" {
		b.WriteString("\n输出摘要: （工具未返回正文）")
	}
	b.WriteString("\n说明: 这是程序记录的后台结果，不是用户发言；完整输出可用 check_background_task 查询。")
	return b.String()
}

// summarizeBackgroundOutput 保留开头（命令在做什么）与结尾（构建/测试的错误
// 通常在最后），中间只写省略了多少行。行数和字符数双重封顶：短行日志不会
// 因为按字符截断而塞进几百行，长行日志也不会撑爆上下文。
func summarizeBackgroundOutput(text string, headLines, tailLines, headRunes, tailRunes int) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if headLines < 0 {
		headLines = 0
	}
	if tailLines < 0 {
		tailLines = 0
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= headLines+tailLines {
		return truncateRunes(text, headRunes+tailRunes)
	}
	head := truncateRunes(strings.Join(lines[:headLines], "\n"), headRunes)
	tail := truncateRunes(strings.Join(lines[len(lines)-tailLines:], "\n"), tailRunes)
	return head + fmt.Sprintf("\n…（中间省略 %d 行）…\n", len(lines)-headLines-tailLines) + tail
}

// exitLabel 把空退出码显示成“未知”，避免把“没拿到”说成 0。
func exitLabel(code string) string {
	if strings.TrimSpace(code) == "" {
		return "未知"
	}
	return code
}

// backgroundExitCode 从工具错误里取子进程退出码。工具成功返回时就是 0；
// 取不到（超时/取消/内部错误）留空，交给展示层说“未知”。
func backgroundExitCode(out toolExecOutcome) string {
	if out.err == nil {
		return "0"
	}
	if m := exitStatusPattern.FindStringSubmatch(out.err.Error()); len(m) == 2 {
		return m[1]
	}
	return ""
}

var exitStatusPattern = regexp.MustCompile(`(?i)exit\s*status\s+(-?\d+)`)

func formatBackgroundHandle(task *backgroundToolTask, threshold time.Duration) string {
	return fmt.Sprintf("已转入后台执行：task_id=%s 工具=%s（已运行超过 %s 阈值）。\n"+
		"命令仍在运行，不要重复执行同一操作；用 check_background_task 查询进度。\n"+
		"完成时结果会自动写入本会话，并按既有回投路径继续处理。",
		task.id, humanToolLabel(task.tool), threshold.Round(time.Second))
}

// canAutoBackground 决定这次调用要不要参与自动后台化。
// 三个必要条件缺一不可：工具在白名单、阈值>0、当前是主会话且存在本轮 run。
// 子代理必须同步拿到结果才能继续循环，因此永远不转后台。
func (s *Service) canAutoBackground(ctx context.Context, name string) bool {
	if s == nil || s.cfg == nil || !backgroundableTools[name] {
		return false
	}
	if s.autoBackgroundSeconds() <= 0 {
		return false
	}
	if depth, ok := ctx.Value(subagentDepthKey{}).(int); ok && depth > 0 {
		return false
	}
	run, _ := ctx.Value(runContextKey{}).(*session.Run)
	return run != nil && run.SessionID > 0
}

func (s *Service) autoBackgroundSeconds() int {
	if s == nil || s.cfg == nil {
		return 0
	}
	raw := s.cfg.AI.ToolBackgroundSeconds
	if raw < 0 {
		return 0
	}
	if raw == 0 {
		return defaultToolBackgroundSeconds
	}
	return raw
}

func (s *Service) backgroundToolMax() int {
	if s == nil || s.cfg == nil || s.cfg.AI.ToolBackgroundMax <= 0 {
		return defaultToolBackgroundMax
	}
	return s.cfg.AI.ToolBackgroundMax
}

func (s *Service) toolResultDisplayMax() int {
	if s == nil || s.cfg == nil || s.cfg.AI.ToolResultMax <= 0 {
		return 3000
	}
	return s.cfg.AI.ToolResultMax
}

func (s *Service) backgroundTools() *toolBackgroundManager {
	s.toolBGOnce.Do(func() {
		s.toolBG = newToolBackgroundManager(s.backgroundToolMax())
	})
	return s.toolBG
}

// StopBackgroundTools 是进程退出策略的一部分：后台工具是进程内的 goroutine，
// 进程退出即丢失；这里只把仍在运行的任务留一条日志，便于从 agent_steps 的
// background 状态与日志对上号。不等待、不伪造完成。
func (s *Service) StopBackgroundTools() {
	if s == nil {
		return
	}
	mg := s.backgroundTools()
	log.Printf("[ai] tool_background_shutdown running=%d (进程退出后这些任务不再恢复；执行记录保留 background 状态)", mg.runningCount())
}

// backgroundInterruptedNote 是重启恢复写进执行记录的原因，也是人能看到
// “这条命令可能已经跑过”的唯一证据。
const backgroundInterruptedNote = "[进程重启] 后台任务随进程退出中断，结果未知；命令可能已执行，请先核对再决定是否重跑。"

// RecoverBackgroundTools 在启动时清理上一进程遗留的后台工具步骤。进程内
// 任务表不会跨重启存在，留下的只有 agent_steps 里的 background 状态；
// 不处置它们就会永远显示“运行中”。
func (s *Service) RecoverBackgroundTools() {
	if s == nil || s.session == nil {
		return
	}
	recovered, err := s.session.RecoverBackgroundSteps(backgroundInterruptedNote)
	if err != nil {
		log.Printf("[ai] tool_background_recover_failed err=%v", err)
		return
	}
	for _, st := range recovered {
		log.Printf("[ai] tool_background_orphan step=%d run=%d session=%d name=%s (进程重启，已判失败并留痕)",
			st.ID, st.RunID, st.SessionID, st.Name)
	}
	if len(recovered) > 0 {
		log.Printf("[ai] tool_background_recover_done count=%d", len(recovered))
	}
}

// registerBackgroundTool 注册查询入口。取回结果不是“再执行一次”，
// 只是读取已经落库/留在进程内的终态。
func (s *Service) registerBackgroundTool() {
	t := NewTool("check_background_task",
		"查询自动转入后台的工具任务。传 task_id 查单个；不传则列出最近的后台任务。任务结束后结果已写入会话历史，不要重新执行原操作。",
		map[string]*ToolParam{
			"task_id": {Type: "string", Description: "run_command 返回的后台 task_id；留空列出最近任务"},
		}, nil, s.checkBackgroundTaskCallback)
	t.Risk = RiskLow
	t.Timeout = 15 * time.Second
	s.tools = append(s.tools, t)
}

func (s *Service) checkBackgroundTaskCallback(_ context.Context, args map[string]interface{}) (string, error) {
	id := strings.TrimSpace(strArg(args, "task_id"))
	mg := s.backgroundTools()
	if id != "" {
		task, ok := mg.check(id)
		if !ok {
			return "找不到该后台任务: " + id + "（进程重启后旧任务不再可查；结果若已写入会话历史，可直接查看历史）", nil
		}
		return formatBackgroundTask(task, 6000), nil
	}
	tasks := mg.list()
	if len(tasks) == 0 {
		return "当前没有后台任务。", nil
	}
	var b strings.Builder
	for i, task := range tasks {
		if i >= 10 {
			b.WriteString("\n…（只列最近 10 条）")
			break
		}
		fmt.Fprintf(&b, "- %s %s %s（%s）\n", task.id, humanToolLabel(task.tool), backgroundStatusLabel(task.status), task.elapsed().Round(time.Second))
	}
	return strings.TrimSpace(b.String()), nil
}

func formatBackgroundTask(task backgroundToolTask, maxOutput int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "后台任务 %s：%s（%s）\n", task.id, humanToolLabel(task.tool), backgroundStatusLabel(task.status))
	fmt.Fprintf(&b, "耗时: %s\n", task.elapsed().Round(time.Second))
	if task.status != "running" {
		fmt.Fprintf(&b, "退出码: %s\n", exitLabel(task.exitCode))
	}
	if task.argsNote != "" {
		b.WriteString("调用参数: " + truncateRunes(redactForStore(task.argsNote), 300) + "\n")
	}
	if task.errText != "" {
		b.WriteString("错误: " + truncateRunes(task.errText, 600) + "\n")
	}
	if task.result != "" {
		b.WriteString("结果:\n" + truncateRunes(task.result, maxOutput))
	}
	if task.status == "running" {
		b.WriteString("\n任务尚未结束；不要重复执行同一操作。")
	}
	return strings.TrimSpace(b.String())
}

// backgroundArgsNote 只记录能帮助辨认任务的参数摘要，并且先脱敏。
func backgroundArgsNote(name string, args map[string]interface{}) string {
	if name == "run_command" {
		return "command=" + strings.TrimSpace(strArg(args, "command"))
	}
	return ""
}

// backgroundTaskSpec 从执行上下文里取出回投所需的最小事实。
// 拿不到 run/session 时 canAutoBackground 已经拒绝，这里返回零值也不会被用到。
func (s *Service) backgroundTaskSpec(ctx context.Context, name string, args map[string]interface{}, step *session.Step) backgroundTaskSpec {
	spec := backgroundTaskSpec{
		Tool:     name,
		ArgsNote: backgroundArgsNote(name, args),
	}
	if run, ok := ctx.Value(runContextKey{}).(*session.Run); ok && run != nil {
		spec.SessionID = run.SessionID
	}
	if step != nil {
		spec.StepID = step.ID
	}
	if ev := core.EventFrom(ctx); ev != nil {
		spec.Scope = "private"
		spec.UserID = ev.UserID
		spec.ActorID = ev.UserID
		if ev.IsGroup() {
			spec.Scope = "group"
			spec.GroupID = ev.GroupID
		}
	}
	if active, _ := ctx.Value(hookTurnKey{}).(bool); active {
		spec.InHook = true
	}
	return spec
}
