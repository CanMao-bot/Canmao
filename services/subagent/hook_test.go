package subagent

import (
	"context"
	"errors"
	"testing"
	"time"
)

type captureSink struct {
	tasks chan Task
}

func (s *captureSink) TaskCompleted(t Task) {
	select {
	case s.tasks <- t:
	default:
	}
}

func TestSubagentCannotSetHook(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{MaxDepth: 1})
	m.SetRunner(r)
	_, err := m.Spawn(Spec{
		Task:  "nested",
		Scope: Scope{Kind: "private", UserID: "u1"},
		Hook:  &HookTarget{ParentSession: 7},
	}, 1)
	if !errors.Is(err, ErrHookScope) {
		t.Fatalf("子代理自设钩子必须被拒绝, got %v", err)
	}
}

func TestCompletionSinkReceivesParentSessionOnly(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	sink := &captureSink{tasks: make(chan Task, 1)}
	m.SetCompletionSink(sink)

	task, err := m.Spawn(Spec{
		Task:    "report",
		Scope:   Scope{Kind: "group", GroupID: "g1"},
		ActorID: "owner",
		Hook:    &HookTarget{ParentSession: 42, Announce: true},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	r.gate <- struct{}{}
	select {
	case got := <-sink.tasks:
		if got.Hook == nil || got.Hook.ParentSession != 42 || !got.Hook.Announce {
			t.Fatalf("完成事件丢失父会话目标: %+v", got.Hook)
		}
		if got.ID != task.ID {
			t.Fatalf("完成事件任务号不一致: %s vs %s", got.ID, task.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("完成事件未送达")
	}
}

func TestTaskWithoutHookDoesNotNotifySink(t *testing.T) {
	r := newGateRunner()
	m, _ := startManager(t, Config{})
	m.SetRunner(r)
	sink := &captureSink{tasks: make(chan Task, 1)}
	m.SetCompletionSink(sink)
	if _, err := m.Spawn(Spec{Task: "plain", Scope: Scope{Kind: "private", UserID: "u1"}}, 0); err != nil {
		t.Fatal(err)
	}
	waitStarts(t, r.started, 1)
	r.gate <- struct{}{}
	select {
	case got := <-sink.tasks:
		t.Fatalf("没有 HookTarget 的任务不应产生钩子: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

var _ = context.Background
