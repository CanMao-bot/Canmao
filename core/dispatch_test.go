package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"
)

type dispatchProbe struct{ started, release, control chan struct{} }

func (*dispatchProbe) Name() string { return "dispatch-test" }
func (p *dispatchProbe) Handle(ctx context.Context, _ *Bot, _ *Event) bool {
	p.started <- struct{}{}
	select {
	case <-p.release:
	case <-ctx.Done():
	}
	return true
}

type shutdownProbe struct{ started, release chan struct{} }

type policyProbe struct{ checked, controls chan string }

func (p *policyProbe) Name() string                              { return "policy-test" }
func (p *policyProbe) Handle(context.Context, *Bot, *Event) bool { return true }
func (p *policyProbe) AllowEvent(ev *Event) bool {
	p.checked <- ev.RawMessage
	return ev.RawMessage != "blocked"
}
func (p *policyProbe) HandleControl(_ context.Context, _ *Bot, ev *Event) bool {
	p.controls <- ev.RawMessage
	return true
}
func TestEventPolicyPrecedesControlPath(t *testing.T) {
	b := NewBot(&Config{})
	p := &policyProbe{checked: make(chan string, 2), controls: make(chan string, 2)}
	b.RegisterService(p)
	b.Dispatch(&Event{Type: "message", RawMessage: "blocked"})
	b.Dispatch(&Event{Type: "message", RawMessage: "allowed"})
	for i := 0; i < 2; i++ {
		select {
		case <-p.checked:
		case <-time.After(time.Second):
			t.Fatal("policy not checked")
		}
	}
	select {
	case v := <-p.controls:
		if v != "allowed" {
			t.Fatal("blocked control passed policy")
		}
	case <-time.After(time.Second):
		t.Fatal("allowed control not processed")
	}
	b.Shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := b.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.controls) != 0 {
		t.Fatal("extra control passed policy")
	}
}

func (*shutdownProbe) Name() string { return "shutdown-test" }
func (p *shutdownProbe) Handle(context.Context, *Bot, *Event) bool {
	close(p.started)
	<-p.release
	return true
}

func TestShutdownWaitsForWorkersAndRejectsNewDispatch(t *testing.T) {
	b := NewBot(&Config{})
	p := &shutdownProbe{make(chan struct{}), make(chan struct{})}
	b.RegisterService(p)
	b.Dispatch(&Event{Type: "message"})
	select {
	case <-p.started:
	case <-time.After(time.Second):
		t.Fatal("任务未启动")
	}
	b.Shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := b.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("必须等待活动任务: %v", err)
	}
	b.Dispatch(&Event{Type: "message"})
	close(p.release)
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := b.Wait(ctx2); err != nil {
		t.Fatal(err)
	}
	if len(b.ingress) != 0 {
		t.Fatal("关闭后不得接收新事件")
	}
}
func (p *dispatchProbe) HandleControl(_ context.Context, _ *Bot, ev *Event) bool {
	if ev.RawMessage != "approve" {
		return false
	}
	p.control <- struct{}{}
	return true
}

func TestFullExecutionPoolStillRoutesControlAndDoesNotBlockReceiver(t *testing.T) {
	b := NewBot(&Config{})
	defer b.Shutdown()
	p := &dispatchProbe{started: make(chan struct{}, maxDispatchConcurrency), release: make(chan struct{}), control: make(chan struct{}, 1)}
	b.RegisterService(p)
	defer close(p.release)
	for i := 0; i < maxDispatchConcurrency; i++ {
		b.Dispatch(&Event{Type: "message", MessageID: fmt.Sprintf("%d", i+1)})
	}
	for i := 0; i < maxDispatchConcurrency; i++ {
		select {
		case <-p.started:
		case <-time.After(2 * time.Second):
			t.Fatal("执行名额未占满")
		}
	}
	returned := make(chan struct{})
	go func() {
		b.Dispatch(&Event{Type: "message", RawMessage: "approve"})
		b.Dispatch(&Event{Type: "message"})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("接收路径等待执行名额")
	}
	select {
	case <-p.control:
	case <-time.After(time.Second):
		t.Fatal("满载时审批回答不能被饿死")
	}
}

type intakeProbe struct {
	name string
	own  bool
	done chan struct{}
}

func (p *intakeProbe) Name() string { return p.name }
func (p *intakeProbe) Handle(context.Context, *Bot, *Event) bool {
	close(p.done)
	return true
}
func (p *intakeProbe) LogsGroupIntake() bool { return p.own }

// B17 ④: 群消息被非 AI 服务截走时, core 必须补一行 stored=false。
// 否则适配层有 inbound、AI 层一行都没有, 真机无法判断"为什么没进上下文"。
func TestGroupIntakeFallbackLogsNonAIConsumer(t *testing.T) {
	var buf bytes.Buffer
	oldWriter, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	b := NewBot(&Config{})
	p := &intakeProbe{name: "community", done: make(chan struct{})}
	b.RegisterService(p)
	b.dispatch(&Event{Type: "message", DetailType: "group", GroupID: "G1", RawMessage: "PRIVATE-BODY"})
	<-p.done

	logged := buf.String()
	for _, want := range []string{"[core] group_msg_intake", "group=G1", "stored=false", "reason=handled_by_community"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("兜底日志缺少 %q:\n%s", want, logged)
		}
	}
	if strings.Contains(logged, "PRIVATE-BODY") {
		t.Fatal("兜底日志打印了正文")
	}
}

// 自己会记录 group_msg_context 的服务(AI)不再让 core 重复打一行。
func TestGroupIntakeFallbackSkipsSelfLoggingService(t *testing.T) {
	var buf bytes.Buffer
	oldWriter, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	b := NewBot(&Config{})
	p := &intakeProbe{name: "ai-agent", own: true, done: make(chan struct{})}
	b.RegisterService(p)
	b.dispatch(&Event{Type: "message", DetailType: "group", GroupID: "G1"})
	<-p.done

	if strings.Contains(buf.String(), "[core] group_msg_intake") {
		t.Fatalf("AI 自己会记录时不应重复兜底:\n%s", buf.String())
	}
}

// 私聊不参与群消息判定, core 不补行, 避免无意义刷屏。
func TestGroupIntakeFallbackIgnoresPrivateMessage(t *testing.T) {
	var buf bytes.Buffer
	oldWriter, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	b := NewBot(&Config{})
	p := &intakeProbe{name: "community", done: make(chan struct{})}
	b.RegisterService(p)
	b.dispatch(&Event{Type: "message", DetailType: "private", UserID: "U1"})
	<-p.done

	if strings.Contains(buf.String(), "[core] group_msg_intake") {
		t.Fatalf("私聊不应产生群消息兜底日志:\n%s", buf.String())
	}
}
