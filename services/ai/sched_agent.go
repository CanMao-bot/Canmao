package ai

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gobot/core"
	"gobot/services/subagent"
	schedstore "gobot/store/sched"
)

// SpawnScheduledAgent is the scheduler -> subagent bridge for Kind=agent.
//
// The scheduler calls it from its own goroutine, not from a QQ event. The
// actor identity, scope and parent session all come from the persisted task
// row; permission levels are re-derived through authority (levelOf), never
// inferred from the task text. The call only enqueues a task and returns; the
// model turn is started by subagent.Manager and its completion is delivered
// through the hook outbox.
func (s *Service) SpawnScheduledAgent(ctx context.Context, t *schedstore.Task) (string, error) {
	if s == nil || s.subagents == nil {
		return "", fmt.Errorf("子代理服务未初始化")
	}
	if t == nil {
		return "", fmt.Errorf("定时任务为空")
	}
	if t.Kind != "agent" {
		return "", fmt.Errorf("不是 agent 类型的定时任务")
	}
	scope := strings.TrimSpace(t.Scope)
	if scope != "group" && scope != "private" {
		return "", fmt.Errorf("定时任务作用域无效: %s", scope)
	}
	if scope == "group" && !s.groupAIEnabled(t.GroupID) {
		return "", fmt.Errorf("本群 AI 未开启或已关闭，拒绝触发定时子代理")
	}
	actor := strings.TrimSpace(t.ActorID)
	if actor == "" {
		actor = strings.TrimSpace(t.UserID)
	}
	if actor == "" {
		return "", fmt.Errorf("定时任务缺少发起人，无法校验权限")
	}

	parent := t.SessionID
	if parent <= 0 {
		se, err := s.session.Lookup(scope, t.GroupID, t.UserID)
		if err != nil {
			return "", fmt.Errorf("解析定时任务父会话失败: %w", err)
		}
		if se == nil {
			return "", fmt.Errorf("定时任务没有可用的父会话")
		}
		parent = se.ID
	}
	se, err := s.session.Get(parent)
	if err != nil || se == nil {
		return "", fmt.Errorf("定时任务父会话不存在")
	}
	if se.Scope != scope {
		return "", fmt.Errorf("定时任务父会话作用域不匹配")
	}
	if scope == "group" && se.GroupID != t.GroupID {
		return "", fmt.Errorf("定时任务父会话群标识不匹配")
	}

	ev := &core.Event{Type: "message", DetailType: scope, UserID: actor, GroupID: t.GroupID}
	isMaster := s.bot != nil && s.bot.Cfg.Bot.MasterID == actor
	if strings.TrimSpace(t.Model) != "" && s.levelOf(s.bot, ev, isMaster) < levelSuper {
		return "", fmt.Errorf("仅主人/管理员可为定时子代理指定模型")
	}

	mode := subagent.Mode(strings.TrimSpace(t.AgentMode))
	if mode == "" {
		mode = subagent.ModeGeneral
	}
	taskMode, ok := subagent.NormalizeTaskMode(t.TaskMode)
	if !ok {
		return "", fmt.Errorf("未知的任务模式: %s", t.TaskMode)
	}
	if taskMode == subagent.TaskModeGoal {
		return "", fmt.Errorf("定时子代理暂不支持 goal（缺少可执行验收检查）")
	}
	timeout := time.Duration(t.TimeoutSec) * time.Second
	spec := subagent.Spec{
		Task:     t.Content,
		Mode:     mode,
		Scope:    subagent.Scope{Kind: scope, GroupID: t.GroupID, UserID: t.UserID},
		ActorID:  actor,
		Timeout:  timeout,
		Notify:   false, // 结果统一走钩子，避免与 B13 回投重复推送
		Prompt:   subagent.PromptSpec{Preset: strings.TrimSpace(t.Prompt)},
		Model:    strings.TrimSpace(t.Model),
		WorkDir:  strings.TrimSpace(t.WorkDir),
		TaskMode: taskMode,
		Hook: &subagent.HookTarget{
			ParentSession: parent,
			Announce:      t.Announce,
		},
		// B21: 定时派生的子代理打自己的桶，不污染 subagent/main。
		UsageCategory: core.UsageCategoryAux + "sched",
	}
	task, err := s.subagents.Spawn(spec, 0)
	if err != nil {
		return "", err
	}
	return task.ID, nil
}
