package adapter

import (
	"testing"

	"github.com/gorilla/websocket"
)

// B16 ①: 未 @ 的群消息要单独声明 1<<31。默认开启(主人已申请到权限),
// 显式关闭时不得出现在 identify 里 —— 声明了未授权 intent 会让平台以
// 4014 关闭连接, 所以开关与降级都必须有机器证据。
func TestIdentifyIntentsIncludeFullGroupMessageByDefault(t *testing.T) {
	bot, err := New(Config{AppID: "A", Secret: "S"})
	if err != nil {
		t.Fatal(err)
	}
	want := intentGroupAndC2C | intentGroupMember | intentFullGroupMsg
	if got := bot.identifyIntents(); got != want {
		t.Fatalf("默认 intents=%#x, want %#x (1<<31 应默认声明)", got, want)
	}
	if intentGroupAndC2C&intentFullGroupMsg != 0 {
		t.Fatal("1<<31 不能与基础 intent 重叠")
	}
}

func TestIdentifyIntentsSkipFullGroupMessageWhenDisabled(t *testing.T) {
	off := false
	bot, err := New(Config{AppID: "A", Secret: "S", FullGroupMsg: &off})
	if err != nil {
		t.Fatal(err)
	}
	want := intentGroupAndC2C | intentGroupMember
	if got := bot.identifyIntents(); got != want {
		t.Fatalf("关闭开关后 intents=%#x, want %#x (不得含 1<<31)", got, want)
	}
}

// 分级降级的完整序列: 第一次 4014 摘 1<<31, 第二次摘 1<<24,
// 第三次已无可摘, 保持 1<<25 裸跑。任何一步都不许把两者一起摘掉。
func TestIntentsDisallowedDowngradesInStages(t *testing.T) {
	bot, err := New(Config{AppID: "A", Secret: "S"})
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

// 开关关闭时 1<<31 从没声明过: 第一次 4014 就应该摘 1<<24,
// 不能为了"分级"空转一轮。这条护住旧部署(没有全量群消息权限)。
func TestIntentsDisallowedSkipsUndeclaredFullGroupMessage(t *testing.T) {
	off := false
	bot, err := New(Config{AppID: "A", Secret: "S", FullGroupMsg: &off})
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
