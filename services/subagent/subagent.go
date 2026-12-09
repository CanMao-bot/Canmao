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
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
	StatusTimeout   Status = "timeout"
)

// Terminal 表示任务是否已经结束。
func (s Status) Terminal() bool {
	switch s {
	case StatusSucceeded, StatusFailed, StatusCanceled, StatusTimeout:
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

// Spec 是一次子代理任务的输入。
type Spec struct {
	Task    string // 任务描述（必填）
	Mode    Mode   // general / build；空值按 general
	Summary string // 调用方显式提供的必要摘要；不是主会话历史
	Scope   Scope
	ActorID string // 发起人标识，用于工具权限/审批校验（不携带会话内容）
	Timeout time.Duration
	Notify  bool // 完成后是否主动推送结果；后台任务为 true，前台等待为 false
}

// RunRequest 是交给 Runner 的干净请求。
type RunRequest struct {
	TaskID  string
	Task    string
	Mode    Mode
	Summary string
	Scope   Scope
	ActorID string
	Depth   int // 当前子代理层级；主会话为 0，第一层子代理为 1
}

// RunResult 是子代理的产出。
type RunResult struct {
	Summary string   // 一句话结论，用于推送标题/摘要
	Output  string   // 完整输出，推送失败时写入记忆层
	Files   []string // 产出文件路径（可选）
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
}

// Brief 返回适合工具输出/日志的单行摘要。
func (t Task) Brief() string {
	var b strings.Builder
	b.WriteString("task_id=" + t.ID)
	b.WriteString(" status=" + string(t.Status))
	if t.Mode != "" {
		b.WriteString(" mode=" + string(t.Mode))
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
	ErrNotFound   = fmt.Errorf("找不到该子代理任务")
	ErrBadSpec    = fmt.Errorf("子代理任务描述不能为空")
)
