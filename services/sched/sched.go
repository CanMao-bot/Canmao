package sched

import (
	"context"
	"log"
	"time"

	"gobot/core"
	"gobot/store/sched"
)

// AgentRunner is implemented by the AI service. It must enqueue work and
// return without waiting for the model turn; results travel through hooks.
type AgentRunner interface {
	SpawnScheduledAgent(ctx context.Context, task *sched.Task) (string, error)
}

// Scheduler 定时任务服务: AI 可自主创建定时提醒/消息
type Scheduler struct {
	store       *sched.Store
	bot         *core.Bot
	agentRunner AgentRunner
	stop        chan struct{}
}

func New(st *sched.Store, bot *core.Bot) *Scheduler {
	return &Scheduler{store: st, bot: bot, stop: make(chan struct{})}
}

// SetAgentRunner 注入 agent 类型任务的发起器。未注入时 agent 任务明确失败，
// 不会退化成“把任务描述当消息发出去”。
func (s *Scheduler) SetAgentRunner(r AgentRunner) { s.agentRunner = r }

func (s *Scheduler) Name() string { return "scheduler" }

// Start 启动调度循环
func (s *Scheduler) Start() {
	go s.loop()
}

func (s *Scheduler) loop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.runDue()
		case <-s.stop:
			return
		}
	}
}

func (s *Scheduler) Close() {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
}

func (s *Scheduler) runDue() {
	now := time.Now().Unix()
	tasks, err := s.store.Due(now)
	if err != nil {
		log.Printf("[sched] 查询到期任务失败: %v", err)
		return
	}
	for _, t := range tasks {
		s.execute(t)
	}
}

// execute 按动作类型分支。message 保持既有行为；agent 只负责发起，绝不把
// 长任务塞进 30 秒的发送上下文。
func (s *Scheduler) execute(t *sched.Task) {
	if t.Kind == "agent" {
		s.executeAgent(t)
		return
	}
	s.executeMessage(t)
}

func (s *Scheduler) executeMessage(t *sched.Task) {
	msg := []core.Segment{core.TextSegment(t.Content)}
	var sendErr error
	if t.Scope == "group" {
		sendErr = s.bot.Sender.SendGroupMsg(t.GroupID, t.UserID, msg)
	} else {
		sendErr = s.bot.Sender.SendPrivateMsg(t.UserID, msg)
	}
	if sendErr != nil {
		log.Printf("[sched] 任务#%d 发送失败: %v", t.ID, sendErr)
	}
	s.advance(t, sendErr == nil)
}

// executeAgent 发起子代理后立即返回。短超时只覆盖“入队”这一步，不覆盖执行；
// 执行结果由 subagent.Manager 完成后写入钩子，再由父会话跑一轮。
func (s *Scheduler) executeAgent(t *sched.Task) {
	if s.agentRunner == nil {
		log.Printf("[sched] agent task skipped id=%d reason=runner_unavailable", t.ID)
		s.advance(t, false)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	id, err := s.agentRunner.SpawnScheduledAgent(ctx, t)
	cancel()
	if err != nil {
		log.Printf("[sched] agent task failed id=%d err=%v", t.ID, err)
		s.advance(t, false)
		return
	}
	log.Printf("[sched] agent task spawned id=%s kind=agent", id)
	s.advance(t, true)
}

// advance 更新重复任务或停用一次性任务。成功与失败共用同一套时间推进，
// 避免失败的一次性任务每 5 秒被无限重试。
func (s *Scheduler) advance(t *sched.Task, ok bool) {
	if t.Type == "repeat" && t.Interval > 0 {
		next := t.TargetAt + t.Interval
		if next <= time.Now().Unix() {
			next = time.Now().Unix() + t.Interval
		}
		if err := s.store.UpdateTarget(t.ID, next, t.RunCount+1); err != nil {
			log.Printf("[sched] 任务#%d 更新时间失败: %v", t.ID, err)
		}
		log.Printf("[sched] 重复任务#%d 下次: %s", t.ID, sched.FormatTime(next))
		return
	}
	if err := s.store.Disable(t.ID); err != nil {
		log.Printf("[sched] 任务#%d 停用失败: %v", t.ID, err)
	}
	if ok {
		// 正文不写日志: 定时内容可能包含用户私事或凭据。
		log.Printf("[sched] 一次性任务#%d 已执行", t.ID)
	} else {
		log.Printf("[sched] 一次性任务#%d 执行失败，已停用", t.ID)
	}
}

// Handle 处理定时命令: /sched list /sched cancel
func (s *Scheduler) Handle(ctx context.Context, bot *core.Bot, ev *core.Event) bool {
	if ev.Type != "message" {
		return false
	}
	// 命令处理由 AI 服务统一做, 这里提供取消命令
	return false
}
