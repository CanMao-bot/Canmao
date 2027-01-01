package community

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	schedstore "gobot/store/sched"
	"gobot/store/session"
)

// CommunityStatusLine is the truthful status text. Community's deterministic
// features (games, menus, moderation) do not use a model; only tasks
// registered through the agent entry below do.
const CommunityStatusLine = "群娱服务已运行（基础功能不使用模型；配置了群娱 AI 任务时才调用）"

// ErrGroupAIDisabled is returned when a community AI task is registered while
// the group AI switch is off. Registration is refused, not deferred: a later
// "/ai on" must not resurrect a task the owner never authorized.
var ErrGroupAIDisabled = errors.New("本群 AI 未开启，拒绝注册群娱 AI 任务")

// AgentTaskRequest describes a community task such as a daily report.
//
// Task is supplied by the feature itself. This gateway deliberately never
// reads another user's private conversation to build it: only the caller's
// explicit text and identifiers are persisted.
type AgentTaskRequest struct {
	GroupID   string
	ActorID   string
	Task      string
	Prompt    string
	Model     string
	WorkDir   string
	TaskMode  string
	AgentMode string
	Announce  bool
	Delay     time.Duration
	Interval  time.Duration
	Repeat    bool
}

// AgentTaskLimits bounds registration so a broken feature cannot enqueue an
// unbounded number of model tasks.
type AgentTaskLimits struct {
	PerGroupDaily int
	GlobalDaily   int
}

func (l AgentTaskLimits) withDefaults() AgentTaskLimits {
	if l.PerGroupDaily <= 0 {
		l.PerGroupDaily = 8
	}
	if l.GlobalDaily <= 0 {
		l.GlobalDaily = 40
	}
	return l
}

// AgentTasks is the community-side registration entry. It enforces the group
// AI switch and frequency limits, then writes a Kind=agent task.
type AgentTasks struct {
	store    *schedstore.Store
	sessions *session.Store
	groupAI  func(string) bool
	limits   AgentTaskLimits
	now      func() time.Time

	mu       sync.Mutex
	perGroup map[string][]int64
	global   []int64
}

// NewAgentTasks builds the gateway. groupAI must be wired to the live AI
// switch (ai.Service.GroupAIEnabled), never to a cached config value.
func NewAgentTasks(store *schedstore.Store, sessions *session.Store, groupAI func(string) bool, limits AgentTaskLimits) *AgentTasks {
	return &AgentTasks{
		store: store, sessions: sessions, groupAI: groupAI, limits: limits.withDefaults(),
		now: time.Now, perGroup: map[string][]int64{},
	}
}

// Register validates and persists one agent task. It returns the scheduled
// task id. No session content is read here beyond the parent session id.
func (a *AgentTasks) Register(ctx context.Context, req AgentTaskRequest) (int64, error) {
	if a == nil || a.store == nil || a.sessions == nil {
		return 0, fmt.Errorf("群娱 AI 任务入口未初始化")
	}
	gid := strings.TrimSpace(req.GroupID)
	if gid == "" {
		return 0, fmt.Errorf("群娱 AI 任务必须指定群")
	}
	if a.groupAI == nil || !a.groupAI(gid) {
		return 0, ErrGroupAIDisabled
	}
	taskText := strings.TrimSpace(req.Task)
	if taskText == "" {
		return 0, fmt.Errorf("群娱 AI 任务描述不能为空")
	}
	actor := strings.TrimSpace(req.ActorID)
	if actor == "" {
		return 0, fmt.Errorf("群娱 AI 任务缺少发起人")
	}
	se, err := a.sessions.Lookup("group", gid, "")
	if err != nil {
		return 0, fmt.Errorf("读取群会话失败: %w", err)
	}
	if se == nil {
		// separate 会话模式下不存在全群共享会话。群娱任务需要一个稳定的
		// 父会话作为钩子目标，因此建立专用的群级会话；它不读取任何人的
		// 私聊内容，也不会被普通用户会话复用。
		se, err = a.sessions.GetCurrent("group", gid, "", "群娱 AI 任务")
		if err != nil || se == nil {
			return 0, fmt.Errorf("创建群娱 AI 父会话失败: %v", err)
		}
	}

	now := a.now()
	if err := a.reserve(gid, now); err != nil {
		return 0, err
	}
	delay := req.Delay
	if delay <= 0 {
		delay = time.Minute
	}
	kind := "once"
	interval := int64(0)
	if req.Repeat && req.Interval > 0 {
		kind = "repeat"
		interval = int64(req.Interval / time.Second)
	}
	t := &schedstore.Task{
		Type:      kind,
		Kind:      "agent",
		Content:   taskText,
		Scope:     "group",
		GroupID:   gid,
		SessionID: se.ID,
		ActorID:   actor,
		Prompt:    strings.TrimSpace(req.Prompt),
		Model:     strings.TrimSpace(req.Model),
		WorkDir:   strings.TrimSpace(req.WorkDir),
		TaskMode:  strings.TrimSpace(req.TaskMode),
		AgentMode: strings.TrimSpace(req.AgentMode),
		Announce:  req.Announce,
		TargetAt:  now.Add(delay).Unix(),
		Interval:  interval,
		Enabled:   true,
		CreatedAt: now.Unix(),
	}
	id, err := a.store.Add(t)
	if err != nil {
		a.release(gid, now)
		return 0, fmt.Errorf("写入群娱 AI 任务失败: %w", err)
	}
	return id, nil
}

// reserve applies the per-group and global rolling 24h caps. The counters are
// process-local by design: the durable task rows remain the source of truth,
// and a restart cannot silently create a burst beyond the cap.
func (a *AgentTasks) reserve(gid string, now time.Time) error {
	cutoff := now.Add(-24 * time.Hour).Unix()
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, list := range a.perGroup {
		a.perGroup[key] = prune(list, cutoff)
		if len(a.perGroup[key]) == 0 {
			delete(a.perGroup, key)
		}
	}
	a.global = prune(a.global, cutoff)
	if len(a.perGroup[gid]) >= a.limits.PerGroupDaily {
		return fmt.Errorf("本群今日群娱 AI 任务已达上限(%d)", a.limits.PerGroupDaily)
	}
	if len(a.global) >= a.limits.GlobalDaily {
		return fmt.Errorf("全局今日群娱 AI 任务已达上限(%d)", a.limits.GlobalDaily)
	}
	a.perGroup[gid] = append(a.perGroup[gid], now.Unix())
	a.global = append(a.global, now.Unix())
	return nil
}

func (a *AgentTasks) release(gid string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if list := a.perGroup[gid]; len(list) > 0 {
		a.perGroup[gid] = list[:len(list)-1]
	}
	if len(a.global) > 0 {
		a.global = a.global[:len(a.global)-1]
	}
}

func prune(list []int64, cutoff int64) []int64 {
	out := list[:0]
	for _, at := range list {
		if at > cutoff {
			out = append(out, at)
		}
	}
	return out
}

// RegisterAgentTask is the community service's public entry for features such
// as farm/mount/fishing daily reports. It is intentionally the only place
// that writes scheduled agent tasks from community code.
func (s *Service) RegisterAgentTask(ctx context.Context, req AgentTaskRequest) (int64, error) {
	if s == nil || s.agentTasks == nil {
		return 0, fmt.Errorf("群娱 AI 任务入口未配置")
	}
	return s.agentTasks.Register(ctx, req)
}

// SetAgentTasks injects the gateway. When nil, community features cannot
// schedule AI work at all (opt-in, like the group AI switch itself).
func (s *Service) SetAgentTasks(a *AgentTasks) { s.agentTasks = a }
