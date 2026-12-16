// Package subagent 提供“把长任务挪出主 turn”的内部子代理。
//
// 设计目标只有一个：主会话在 QQ 上不被长任务拖住。
//   - 主 turn 只做一次非阻塞入队，立即返回 task_id；模型调用、构建、测试
//     全部发生在独立 worker 里，主会话不等待。
//   - 子代理有独立上下文：只拿到任务描述与调用方显式给出的必要摘要，
//     绝不携带主会话历史（否则上下文照样爆，隔离就白做了）。
//   - 有界：队列容量、同会话并发、构建类全局并发都有硬上限；超限排队，
//     队列也满时立即报错，绝不无界增长。
//   - 可取消、可超时：取消会真正 cancel 底层 context，而不是只改状态。
//   - 结束后的结果由注入的 Deliverer 回投；回投失败必须由 Deliverer 自己
//     降级（写记忆层），Manager 不会静默吞掉结果。
//
// 队列与停机 drain 的模式沿用 services/autonote：有界 channel/slice + 单
// 调度循环 + 停机时清空未开始任务 + 等待在途任务退出。
package subagent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Mode 决定并发配额。build 类任务（构建、测试、长编译）全局只允许 1 个，
// 避免把机器打满反而让所有任务都变慢。
type Mode string

const (
	ModeGeneral Mode = "general"
	ModeBuild   Mode = "build"
)

// Status 是任务生命周期状态。
type Status string

const (
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	// StatusPartial 表示任务在预算/连续失败前保住了已有进展：结论必须写清
	// 已完成什么、缺什么。它不是“失败”，也不能被当成完成。
	StatusPartial Status = "partial"
	// StatusUndetermined 表示任务提前结束且没有任何可确认的进展（例如第一次
	// 模型调用就连续失败）。用于和“做了一部分”区分开。
	StatusUndetermined Status = "undetermined"
	StatusFailed       Status = "failed"
	StatusCanceled     Status = "canceled"
	StatusTimeout      Status = "timeout"
)

// Terminal 表示任务是否已经结束。
func (s Status) Terminal() bool {
	switch s {
	case StatusSucceeded, StatusPartial, StatusUndetermined, StatusFailed, StatusCanceled, StatusTimeout:
		return true
	}
	return false
}

// Scope 是任务结果可见范围，与 autonote 的作用域语义保持一致：
// group / private，group+separate 时再带 UserID。
type Scope struct {
	Kind    string
	GroupID string
	UserID  string
}

// Key 是规范化作用域标识。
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

// Valid 判断作用域是否可用于回投与降级落盘。
func (s Scope) Valid() bool {
	switch s.Kind {
	case "group":
		return strings.TrimSpace(s.GroupID) != ""
	case "private":
		return strings.TrimSpace(s.UserID) != ""
	}
	return false
}

// TaskMode 决定子代理怎么执行一次任务。它和 Mode（并发配额）是两件事：
// Mode 管“占几个槽位”，TaskMode 管“允许做什么、什么时候算结束”。
type TaskMode string

const (
	// TaskModeNormal 是既有行为：做完即止，返回结果。空值按 normal 处理，
	// 保证 B18 之前的调用方（以及反序列化出来的旧请求）行为完全不变。
	TaskModeNormal TaskMode = "normal"
	// TaskModePlan 只产出计划：任何有副作用的工具都由程序拒绝，不靠提示词自觉。
	TaskModePlan TaskMode = "plan"
	// TaskModeGoal 迭代到程序侧验收检查通过为止；模型自述“完成”不算完成。
	TaskModeGoal TaskMode = "goal"
)

// NormalizeTaskMode 归一化任务模式；空值按 normal。
func NormalizeTaskMode(raw string) (TaskMode, bool) {
	switch TaskMode(strings.ToLower(strings.TrimSpace(raw))) {
	case "", TaskModeNormal:
		return TaskModeNormal, true
	case TaskModePlan:
		return TaskModePlan, true
	case TaskModeGoal:
		return TaskModeGoal, true
	default:
		return "", false
	}
}

// PromptSpec 是子代理提示词来源，三选一。空值表示使用预设 subagent。
//
// 预设从 <prompt_dir>/<preset>.md 读取（work / code / subagent）；读不到就
// 明确报错，绝不静默回退到写死的副本（B18 硬要求）。Inline 与 File 属于
// 高权限入口，只允许主人/管理员使用。
type PromptSpec struct {
	Preset string `json:"preset,omitempty"` // work / code / subagent
	Inline string `json:"inline,omitempty"` // 内联提示词正文
	File   string `json:"file,omitempty"`   // 工作目录内（或允许根内）的文件路径
}

// IsZero 表示没有显式指定来源。
func (p PromptSpec) IsZero() bool {
	return strings.TrimSpace(p.Preset) == "" && strings.TrimSpace(p.Inline) == "" && strings.TrimSpace(p.File) == ""
}

// Kind 返回来源类型：preset / inline / file / 空（默认预设）。
func (p PromptSpec) Kind() string {
	n := 0
	kind := ""
	if strings.TrimSpace(p.Preset) != "" {
		n++
		kind = "preset"
	}
	if strings.TrimSpace(p.Inline) != "" {
		n++
		kind = "inline"
	}
	if strings.TrimSpace(p.File) != "" {
		n++
		kind = "file"
	}
	if n > 1 {
		return "ambiguous"
	}
	return kind
}

// UnmarshalJSON 兼容 `"prompt":"code"` 这种简写（只可能是预设名），
// 也兼容 `{"preset":"code"}` 对象形式。缺省字段保持零值，旧任务 JSON
// 因此可以原样解码。
func (p *PromptSpec) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*p = PromptSpec{}
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var preset string
		if err := json.Unmarshal(data, &preset); err != nil {
			return err
		}
		*p = PromptSpec{Preset: preset}
		return nil
	}
	type plain PromptSpec
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*p = PromptSpec(value)
	return nil
}

// Goal 是 TaskModeGoal 的验收规格。
//
// Criteria 是给人看/给模型读的验收条件文本；真正决定“完成”的是 Checks：
// 由程序在 WorkDir 里执行的验收命令，必须全部成功才算满足。Checks 为空时
// 程序只会返回“无法判定”，不会接受模型自述完成。
type Goal struct {
	Criteria      string   `json:"criteria,omitempty"`
	Checks        []string `json:"checks,omitempty"`
	MaxIterations int      `json:"max_iterations,omitempty"`
	MaxTokens     int      `json:"max_tokens,omitempty"`
}

// 预算与规模上限。零值由 NormalizeSpec 补齐；超过硬上限一律收敛到上限。
const (
	GoalDefaultIterations = 4
	GoalMaxIterations     = 10
	GoalDefaultTokens     = 120000
	GoalMaxTokens         = 400000
	GoalMaxChecks         = 5
	MaxPromptInlineRunes  = 20000
	MaxTimeout            = 30 * time.Minute
)

// HookTarget binds a completion hook to the exact parent conversation that
// started the task. ParentSession is the session row id; the hook layer
// re-checks its scope before injecting anything.
type HookTarget struct {
	ParentSession int64 `json:"parent_session"`
	Announce      bool  `json:"announce,omitempty"`
}

// Valid reports whether the target is usable. A zero target is never a
// wildcard and is rejected before the task is queued.
func (h HookTarget) Valid() bool { return h.ParentSession > 0 }

// Spec 是一次子代理任务的输入。
type Spec struct {
	Task    string // 任务描述（必填）
	Mode    Mode   // general / build；空值按 general
	Summary string // 调用方显式提供的必要摘要；不是主会话历史
	Scope   Scope
	ActorID string // 发起人标识，用于工具权限/审批校验（不携带会话内容）
	Timeout time.Duration
	Notify  bool // 完成后是否主动推送结果；后台任务为 true，前台等待为 false

	// Hook 为空时完全不创建钩子事件，既有调用方行为不变。
	// 只有顶层调用方(主会话/定时任务)可以设置；子代理自设会被 Spawn 拒绝。
	Hook *HookTarget `json:"hook,omitempty"`
	// UsageCategory 覆盖 B21 的默认 subagent 类别。定时任务用它标 aux:sched，
	// 空值保持 subagent，旧调用方行为不变。
	UsageCategory string `json:"usage_category,omitempty"`

	// B18 可配规格。全部为零值时行为与 B18 之前一致。
	Prompt   PromptSpec `json:"prompt,omitempty"`
	Model    string     `json:"model,omitempty"`
	Thinking string     `json:"thinking,omitempty"` // on / off / low / medium / high
	Compact  int        `json:"compact,omitempty"`  // 0=继承 CompactToken, >0=阈值, <0=关闭
	WorkDir  string     `json:"workdir,omitempty"`
	// WorkDirAllowUnmarked 允许 workdir 指向会话根外、但没有项目标志文件的目录。
	// 只对主人/管理员生效；空目录照样拒绝（B23）。
	WorkDirAllowUnmarked bool     `json:"workdir_allow_unmarked,omitempty"`
	TaskMode             TaskMode `json:"task_mode,omitempty"`
	Goal                 Goal     `json:"goal,omitempty"`
}

// NormalizeSpec 校验并补齐一次任务规格。它只做与执行器无关的校验：
// 提示词文件是否存在、工作目录是否在允许根内，必须由 Runner 侧（有作用域
// 上下文的地方）执行，不能在这里按字符串猜。
func NormalizeSpec(spec Spec) (Spec, error) {
	spec.Task = trimSpace(spec.Task)
	if spec.Task == "" {
		return Spec{}, ErrBadSpec
	}
	if spec.Mode == "" {
		spec.Mode = ModeGeneral
	}
	if spec.Mode != ModeGeneral && spec.Mode != ModeBuild {
		return Spec{}, fmt.Errorf("%w: 未知的子代理并发模式 %s", ErrBadSpec, spec.Mode)
	}
	mode, ok := NormalizeTaskMode(string(spec.TaskMode))
	if !ok {
		return Spec{}, fmt.Errorf("%w: 未知的任务模式 %s（可用: normal, plan, goal）", ErrBadSpec, spec.TaskMode)
	}
	spec.TaskMode = mode
	switch spec.Prompt.Kind() {
	case "ambiguous":
		return Spec{}, fmt.Errorf("%w: 提示词来源只能三选一（预设名 / 内联文本 / 文件路径）", ErrBadSpec)
	}
	if p := strings.TrimSpace(spec.Prompt.Preset); p != "" {
		switch strings.ToLower(p) {
		case "work", "code", "subagent":
			spec.Prompt.Preset = strings.ToLower(p)
		default:
			return Spec{}, fmt.Errorf("%w: 未知的提示词预设 %s（可用: work, code, subagent）", ErrBadSpec, p)
		}
	}
	if spec.Hook != nil && !spec.Hook.Valid() {
		return Spec{}, fmt.Errorf("%w: 钩子必须指向有效的父会话", ErrBadSpec)
	}
	spec.Prompt.Inline = strings.TrimSpace(spec.Prompt.Inline)
	spec.Prompt.File = strings.TrimSpace(spec.Prompt.File)
	if n := len([]rune(spec.Prompt.Inline)); n > MaxPromptInlineRunes {
		return Spec{}, fmt.Errorf("%w: 内联提示词过长(%d 字符, 上限 %d)", ErrBadSpec, n, MaxPromptInlineRunes)
	}
	switch strings.ToLower(strings.TrimSpace(spec.Thinking)) {
	case "":
		spec.Thinking = ""
	case "on", "off", "low", "medium", "high":
		spec.Thinking = strings.ToLower(strings.TrimSpace(spec.Thinking))
	default:
		return Spec{}, fmt.Errorf("%w: 未知的思考设置 %s（可用: on, off, low, medium, high）", ErrBadSpec, spec.Thinking)
	}
	spec.Model = strings.TrimSpace(spec.Model)
	spec.WorkDir = strings.TrimSpace(spec.WorkDir)
	// Timeout 的缺省值由 Manager 决定（Config.DefaultTimeout 可配），
	// 这里只做硬上限收敛。
	if spec.Timeout > MaxTimeout {
		spec.Timeout = MaxTimeout
	}
	if spec.TaskMode != TaskModeGoal && !spec.Goal.IsZero() {
		return Spec{}, fmt.Errorf("%w: goal 只用于 task_mode=goal", ErrBadSpec)
	}
	if spec.TaskMode == TaskModeGoal {
		spec.Goal = normalizeGoal(spec.Goal)
	}
	return spec, nil
}

// IsZero 判断 Goal 是否为空。
func (g Goal) IsZero() bool {
	return strings.TrimSpace(g.Criteria) == "" && len(g.Checks) == 0 && g.MaxIterations == 0 && g.MaxTokens == 0
}

func normalizeGoal(g Goal) Goal {
	g.Criteria = strings.TrimSpace(g.Criteria)
	if g.MaxIterations <= 0 {
		g.MaxIterations = GoalDefaultIterations
	}
	if g.MaxIterations > GoalMaxIterations {
		g.MaxIterations = GoalMaxIterations
	}
	if g.MaxTokens <= 0 {
		g.MaxTokens = GoalDefaultTokens
	}
	if g.MaxTokens > GoalMaxTokens {
		g.MaxTokens = GoalMaxTokens
	}
	if len(g.Checks) > GoalMaxChecks {
		g.Checks = g.Checks[:GoalMaxChecks]
	}
	checks := make([]string, 0, len(g.Checks))
	for _, c := range g.Checks {
		if c = strings.TrimSpace(c); c != "" {
			checks = append(checks, c)
		}
	}
	g.Checks = checks
	return g
}

// GoalVerdict 是程序侧对 goal 的判定结果。模型自述不参与判定。
type GoalVerdict string

const (
	GoalNotApplicable GoalVerdict = ""             // 非 goal 任务
	GoalSatisfied     GoalVerdict = "satisfied"    // 验收检查全部通过
	GoalFailed        GoalVerdict = "failed"       // 验收检查明确失败
	GoalUndetermined  GoalVerdict = "undetermined" // 无法判定（无检查/被拒/预算耗尽）
)

// RunRequest 是交给 Runner 的干净请求。
type RunRequest struct {
	TaskID  string
	Task    string
	Mode    Mode
	Summary string
	Scope   Scope
	ActorID string
	Depth   int // 当前子代理层级；主会话为 0，第一层子代理为 1

	Prompt   PromptSpec
	Model    string
	Thinking string
	Compact  int
	WorkDir  string
	// WorkDirAllowUnmarked 由调用方显式设置；只有会话根之外的目录才受它影响。
	WorkDirAllowUnmarked bool
	TaskMode             TaskMode
	Goal                 Goal
	Timeout              time.Duration
	UsageCategory        string
}

// RunResult 是子代理的产出。
type RunResult struct {
	Summary string   // 一句话结论，用于推送标题/摘要
	Output  string   // 完整输出，推送失败时写入记忆层
	Files   []string // 产出文件路径（可选）

	// Outcome 为空表示 succeeded（兼容旧 Runner）。partial/undetermined
	// 用来保留“做到哪一步”而不是只报一句失败；其余值由 Manager 归一。
	Outcome Status

	// goal 任务的程序侧判定。非 goal 任务保持空值。
	Verdict       GoalVerdict
	VerdictDetail string

	// ErrorKind 是失败类别短标签（超时/模型调用失败/被拒绝…），由执行器在
	// 失败处标注。钩子注入与回投只读这个标签，绝不解析错误文本猜原因。
	ErrorKind string
	// Progress 是失败前已完成的事实摘要（跑了几轮、调过什么工具、有哪些
	// 降级）。终态失败时父会话靠它判断该重派、改方案，还是如实报告没做成。
	Progress string
}

// Runner 执行一次子代理任务。生产实现复用 services/ai 的 agent 循环；
// 测试注入确定性的 fake。Runner 必须响应 ctx 取消。
type Runner interface {
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}

// Delivery 是一次回投的结果。
type Delivery struct {
	Pushed       bool   // 是否成功推送
	FallbackPath string // 推送失败时降级写入记忆层的笔记路径
	Error        string // 推送/降级过程中的错误（最终仍失败时非空）
}

// Deliverer 负责把已完成任务的结果送回会话。实现必须保证：
//   - 群消息推送前检查 allow_proactive_msg；
//   - 推送失败时降级写入对应 scope 的记忆层；
//   - 不允许把结果静默丢弃。
type Deliverer interface {
	Deliver(ctx context.Context, t Task) Delivery
}

// Task 是任务快照（只读副本）。所有时间与状态都在加锁时复制。
type Task struct {
	ID         string
	Status     Status
	Mode       Mode
	Task       string
	Summary    string
	Output     string
	Files      []string
	Error      string
	Depth      int
	Scope      Scope
	QueuedAt   time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	Delivery   Delivery

	// ActorID 是发起人标识。执行与回投必须落在同一个工作区/权限作用域,
	// 所以任务快照要保留它, 不能只存在 RunRequest 里。
	ActorID string

	// B18 规格快照。只读副本, 便于工具输出/日志/回投说明本次任务的配置。
	TaskMode      TaskMode
	PromptKind    string // preset / inline / file / 空(默认预设)
	PromptName    string // preset 名称或文件名(不含正文)
	Model         string
	Thinking      string
	WorkDir       string
	Compact       int
	Verdict       GoalVerdict
	VerdictDetail string

	// 失败摘要的两个事实来源（见 RunResult）。空值表示执行器没有标注，
	// 展示层必须如实写“未标注”，不能猜。
	ErrorKind string
	Progress  string

	// Hook 是完成事件的目标父会话；空表示本任务不触发钩子。
	Hook          *HookTarget
	UsageCategory string
}

// Brief 返回适合工具输出/日志的单行摘要。
func (t Task) Brief() string {
	var b strings.Builder
	b.WriteString("task_id=" + t.ID)
	b.WriteString(" status=" + string(t.Status))
	if t.Mode != "" {
		b.WriteString(" mode=" + string(t.Mode))
	}
	if t.TaskMode != "" && t.TaskMode != TaskModeNormal {
		b.WriteString(" task_mode=" + string(t.TaskMode))
	}
	if t.Verdict != GoalNotApplicable {
		b.WriteString(" verdict=" + string(t.Verdict))
	}
	if t.Model != "" {
		b.WriteString(" model=" + t.Model)
	}
	if t.WorkDir != "" {
		b.WriteString(" workdir=" + t.WorkDir)
	}
	if t.Summary != "" {
		b.WriteString(" summary=" + clampRunes(t.Summary, 300))
	}
	if t.Error != "" {
		b.WriteString(" error=" + clampRunes(t.Error, 300))
	}
	if len(t.Files) > 0 {
		b.WriteString(" files=" + strings.Join(t.Files, ","))
	}
	if t.Delivery.FallbackPath != "" {
		b.WriteString(" fallback=" + t.Delivery.FallbackPath)
	}
	return b.String()
}

func clampRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}

// 预定义错误：调用方（工具层）据此给出明确的中文提示。
var (
	ErrNotRunning = fmt.Errorf("子代理服务未启动")
	ErrStopped    = fmt.Errorf("子代理服务正在停止，不再接收新任务")
	ErrQueueFull  = fmt.Errorf("子代理队列已满，请稍后再试")
	ErrDepthLimit = fmt.Errorf("子代理不能再启动子代理（已达到嵌套深度上限）")
	ErrHookScope  = fmt.Errorf("子代理不能设置钩子或指向其他会话")
	ErrNotFound   = fmt.Errorf("找不到该子代理任务")
	ErrBadSpec    = fmt.Errorf("子代理任务描述不能为空")
	// ErrDuplicateTask 表示同一 scope 内已有等价任务，Spawn 返回的是已有任务。
	// 调用方应当把已有 task_id 原样告诉模型，而不是换个措辞再派一次。
	ErrDuplicateTask = fmt.Errorf("同一作用域已有等价任务，未重复派发")
)

// DuplicateTaskError 携带被复用的任务快照，方便工具层直接回一句
// "已存在相同任务 task_id=… 状态=…"。
type DuplicateTaskError struct {
	Task Task
}

func (e *DuplicateTaskError) Error() string {
	return fmt.Sprintf("%v: %s", ErrDuplicateTask, e.Task.ID)
}

// Is 让 errors.Is(err, ErrDuplicateTask) 也能匹配。
func (e *DuplicateTaskError) Is(target error) bool { return target == ErrDuplicateTask }
