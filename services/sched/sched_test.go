package sched

import (
	"context"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/sched"
)

type fakeSender struct {
	groupMsgs   []string
	privateMsgs []string
}

func (f *fakeSender) SendGroupMsg(gid, uid string, msg []core.Segment) error {
	for _, s := range msg {
		if s.Type == "text" {
			f.groupMsgs = append(f.groupMsgs, s.Data["text"].(string))
		}
	}
	return nil
}
func (f *fakeSender) SendPrivateMsg(uid string, msg []core.Segment) error {
	for _, s := range msg {
		if s.Type == "text" {
			f.privateMsgs = append(f.privateMsgs, s.Data["text"].(string))
		}
	}
	return nil
}

func TestSchedulerOnce(t *testing.T) {
	dir := t.TempDir()
	st, err := sched.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	snd := &fakeSender{}
	bot := core.NewBot(&core.Config{})
	bot.SetSender(snd)

	s := New(st, bot)

	// 添加一个已到期的一次性任务(私聊)
	id, _ := st.Add(&sched.Task{
		Type: "once", Content: "提醒喝水", Scope: "private", UserID: "100",
		TargetAt: time.Now().Unix() - 1, Enabled: true, CreatedAt: time.Now().Unix(),
	})

	s.runDue()
	if len(snd.privateMsgs) != 1 || snd.privateMsgs[0] != "提醒喝水" {
		t.Fatalf("私聊任务未触发: %v", snd.privateMsgs)
	}

	// 任务应被停用
	tasks, _ := st.List("private", "", "100")
	for _, tk := range tasks {
		if tk.ID == id && tk.Enabled {
			t.Fatal("一次性任务执行后应停用")
		}
	}
}

func TestSchedulerRepeat(t *testing.T) {
	dir := t.TempDir()
	st, _ := sched.New(dir)
	defer st.Close()

	snd := &fakeSender{}
	bot := core.NewBot(&core.Config{})
	bot.SetSender(snd)
	s := New(st, bot)

	st.Add(&sched.Task{
		Type: "repeat", Content: "每10分钟", Scope: "group", GroupID: "123", UserID: "100",
		TargetAt: time.Now().Unix() - 1, Interval: 600, Enabled: true, CreatedAt: time.Now().Unix(),
	})
	s.runDue()

	if len(snd.groupMsgs) != 1 {
		t.Fatalf("群任务未触发: %v", snd.groupMsgs)
	}
	// 重复任务应保留启用且更新下次时间
	tasks, _ := st.List("group", "123", "100")
	for _, tk := range tasks {
		if !tk.Enabled {
			t.Fatal("重复任务应保持启用")
		}
		if tk.TargetAt <= time.Now().Unix() {
			t.Fatalf("重复任务下次时间应更新, got %d", tk.TargetAt)
		}
		if tk.RunCount != 1 {
			t.Fatalf("RunCount = %d, want 1", tk.RunCount)
		}
	}
}

type fakeAgent struct {
	called chan *sched.Task
	id     string
	err    error
}

func (f *fakeAgent) SpawnScheduledAgent(ctx context.Context, t *sched.Task) (string, error) {
	if f.called != nil {
		f.called <- t
	}
	return f.id, f.err
}

func newAgentTestScheduler(t *testing.T) (*Scheduler, *sched.Store, *fakeSender) {
	t.Helper()
	st, err := sched.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sender := &fakeSender{}
	bot := core.NewBot(&core.Config{})
	bot.SetSender(sender)
	return New(st, bot), st, sender
}

func dueTask(t *testing.T, st *sched.Store, task *sched.Task) *sched.Task {
	t.Helper()
	if task.TargetAt == 0 {
		task.TargetAt = time.Now().Unix() - 1
	}
	if task.CreatedAt == 0 {
		task.CreatedAt = time.Now().Unix()
	}
	if task.Type == "" {
		task.Type = "once"
	}
	if _, err := st.Add(task); err != nil {
		t.Fatal(err)
	}
	list, err := st.Due(time.Now().Unix())
	if err != nil || len(list) != 1 {
		t.Fatalf("due=%+v err=%v", list, err)
	}
	return list[0]
}

func TestAgentKindSpawnsWithoutSendingOrWaiting(t *testing.T) {
	sc, st, sender := newAgentTestScheduler(t)
	fake := &fakeAgent{called: make(chan *sched.Task, 1), id: "sa-test"}
	sc.SetAgentRunner(fake)
	task := dueTask(t, st, &sched.Task{
		Kind: "agent", Content: "daily report", Scope: "group", GroupID: "G",
		ActorID: "owner", SessionID: 9, Announce: true, Enabled: true,
	})
	sc.execute(task)
	select {
	case got := <-fake.called:
		if got.ID != task.ID || got.Kind != "agent" {
			t.Fatalf("runner 收到的任务不对: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("agent runner 未被调用")
	}
	if len(sender.groupMsgs)+len(sender.privateMsgs) != 0 {
		t.Fatalf("agent 类型不得把任务描述当消息发送: %+v %+v", sender.groupMsgs, sender.privateMsgs)
	}
	list, _ := st.List("group", "G", "")
	if list[0].Enabled {
		t.Fatal("一次性 agent 任务执行后应停用")
	}
}

func TestAgentKindWithoutRunnerFailsClosed(t *testing.T) {
	sc, st, sender := newAgentTestScheduler(t)
	task := dueTask(t, st, &sched.Task{Kind: "agent", Content: "x", Scope: "private", UserID: "u1", Enabled: true})
	sc.execute(task)
	if len(sender.privateMsgs) != 0 {
		t.Fatal("runner 缺失时不得退化成发消息")
	}
	list, _ := st.List("private", "", "u1")
	if list[0].Enabled {
		t.Fatal("失败的一次性任务应停用，避免每 5 秒重试")
	}
}
