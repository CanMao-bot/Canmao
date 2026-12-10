package adapter

import (
	"testing"

	"github.com/gorilla/websocket"
)

// B17 ①: 1<<31 不是接收未 @ 群消息的钥匙。2026-12-10 真机实测: 只声明
// 1<<25 就收到了 24 条 GROUP_MESSAGE_CREATE; 多声明 1<<31 反而让 identify
// 被 4009 拒绝, bot 退避起不来。所以默认 intents 不得含这一位。
func TestIdentifyIntentsExcludeExperimentalFullGroupMessageByDefault(t *testing.T) {
	bot, err := New(Config{AppID: "A", Secret: "S"})
	if err != nil {
		t.Fatal(err)
	}
	want := intentGroupAndC2C | intentGroupMember
	if got := bot.identifyIntents(); got != want {
		t.Fatalf("默认 intents=%#x, want %#x (默认不得声明 1<<31)", got, want)
	}
	if intentGroupAndC2C&intentFullGroupMsg != 0 {
		t.Fatal("1<<31 不能与基础 intent 重叠")
	}
}

// 实验开关只认显式 true: 打开时才多声明 1<<31; nil 与 false 都不声明。
func TestIdentifyIntentsIncludeFullGroupMessageOnlyWhenExplicitlyEnabled(t *testing.T) {
	on := true
	bot, err := New(Config{AppID: "A", Secret: "S", FullGroupMsg: &on})
	if err != nil {
		t.Fatal(err)
	}
	want := intentGroupAndC2C | intentGroupMember | intentFullGroupMsg
	if got := bot.identifyIntents(); got != want {
		t.Fatalf("显式开启后 intents=%#x, want %#x", got, want)
	}

	off := false
	botOff, err := New(Config{AppID: "A", Secret: "S", FullGroupMsg: &off})
	if err != nil {
		t.Fatal(err)
	}
	if got := botOff.identifyIntents(); got != intentGroupAndC2C|intentGroupMember {
		t.Fatalf("显式关闭后 intents=%#x, 不得含 1<<31", got)
	}
}

// 4014 的分级降级保留 B16 语义: 显式声明了 1<<31 时, 第一次先摘它,
// 第二次才摘 1<<24, 第三次保持 1<<25 裸跑。不能一把梭。
func TestIntentsDisallowedDowngradesInStages(t *testing.T) {
	on := true
	bot, err := New(Config{AppID: "A", Secret: "S", FullGroupMsg: &on})
	if err != nil {
		t.Fatal(err)
	}
	sess := &gatewaySession{cli: bot}
	reject := func() error {
		t.Helper()
		return sess.closeReason(&websocket.CloseError{Code: closeIntentsDisallowed})
	}

	if err := reject(); err == nil {
		t.Fatal("4014 必须返回错误以触发重连")
	}
	if bot.fullGroupMsg.Load() || !bot.memberEvents.Load() {
		t.Fatalf("第一次 4014 只应摘 1<<31: full=%v member=%v", bot.fullGroupMsg.Load(), bot.memberEvents.Load())
	}
	if got, want := bot.identifyIntents(), intentGroupAndC2C|intentGroupMember; got != want {
		t.Fatalf("第一次降级后 intents=%#x, want %#x", got, want)
	}

	if err := reject(); err == nil {
		t.Fatal("第二次 4014 仍须返回错误")
	}
	if bot.fullGroupMsg.Load() || bot.memberEvents.Load() {
		t.Fatalf("第二次 4014 应摘 1<<24: full=%v member=%v", bot.fullGroupMsg.Load(), bot.memberEvents.Load())
	}
	if got := bot.identifyIntents(); got != intentGroupAndC2C {
		t.Fatalf("第二次降级后 intents=%#x, want %#x(裸 1<<25)", got, intentGroupAndC2C)
	}

	for i := 0; i < 2; i++ {
		if err := reject(); err == nil {
			t.Fatal("裸 intents 被拒时仍须返回错误, 但状态不许再变")
		}
		if got := bot.identifyIntents(); got != intentGroupAndC2C {
			t.Fatalf("已无可摘除的 intent, 仍变成了 %#x", got)
		}
	}
}

// 默认不声明 1<<31 时: 第一次 4014 直接摘 1<<24, 不能为了"分级"空转一轮。
func TestIntentsDisallowedSkipsUndeclaredFullGroupMessage(t *testing.T) {
	bot, err := New(Config{AppID: "A", Secret: "S"})
	if err != nil {
		t.Fatal(err)
	}
	sess := &gatewaySession{cli: bot}
	if err := sess.closeReason(&websocket.CloseError{Code: closeIntentsDisallowed}); err == nil || bot.memberEvents.Load() {
		t.Fatal("未声明 1<<31 时, 第一次 4014 应直接摘 1<<24", err)
	}
	if got := bot.identifyIntents(); got != intentGroupAndC2C {
		t.Fatalf("降级后 intents=%#x, want %#x", got, intentGroupAndC2C)
	}
}