package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// B17 ② 的硬要求: 连续 3 次 identify 未就绪(4009/鉴权被拒/无 READY)后,
// 第 4 次 identify 必须少一位可选 intent, 而不是继续用同一组 intents
// 无限退避。顺序按任务书: 先 1<<24, 再实验位 1<<31, 最后裸 1<<25。
func TestThreeIdentifyFailuresDropMemberEventIntent(t *testing.T) {
	on := true
	bot, err := New(Config{AppID: "A", Secret: "S", FullGroupMsg: &on})
	if err != nil {
		t.Fatal(err)
	}
	if got := bot.identifyIntents(); got != intentGroupAndC2C|intentGroupMember|intentFullGroupMsg {
		t.Fatalf("初始 intents=%#x", got)
	}

	// 每个会话只计一次: 模拟三次独立的 4009/未就绪会话。
	for i := 0; i < identifyFailureLimit; i++ {
		s := &gatewaySession{cli: bot}
		s.noteFailure()
		s.noteFailure() // 同一会话不许双计
	}
	want := intentGroupAndC2C | intentFullGroupMsg
	if got := bot.identifyIntents(); got != want {
		t.Fatalf("连续 3 次失败后第 4 次 identify=%#x, want %#x (必须少了 1<<24)", got, want)
	}
	if bot.memberEvents.Load() {
		t.Fatal("1<<24 没有被摘除")
	}
}

func TestSixIdentifyFailuresDropExperimentalIntent(t *testing.T) {
	on := true
	bot, err := New(Config{AppID: "A", Secret: "S", FullGroupMsg: &on})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2*identifyFailureLimit; i++ {
		bot.noteIdentifyFailure()
	}
	if got := bot.identifyIntents(); got != intentGroupAndC2C {
		t.Fatalf("连续 6 次失败后 intents=%#x, want %#x(实验位也应摘除)", got, intentGroupAndC2C)
	}
	if bot.fullGroupMsg.Load() || bot.memberEvents.Load() {
		t.Fatalf("可选 intent 未清空: full=%v member=%v", bot.fullGroupMsg.Load(), bot.memberEvents.Load())
	}
}

// 最小声明仍失败时: 状态稳定在 1<<25, 不 panic, 并且仍会继续重试。
func TestBareIntentKeepsRetryingAfterMoreFailures(t *testing.T) {
	bot, err := New(Config{AppID: "A", Secret: "S"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3*identifyFailureLimit; i++ {
		bot.noteIdentifyFailure()
	}
	if got := bot.identifyIntents(); got != intentGroupAndC2C {
		t.Fatalf("裸跑 intents=%#x, want %#x", got, intentGroupAndC2C)
	}
	wait := bot.nextDelay(&gatewayIdentifyError{Err: errors.New("4009")})
	if wait <= 0 {
		t.Fatal("必须继续重试, 不能返回 0 等待")
	}
}

// 收到 READY 后连续失败计数清零: 之前攒的失败不能在第 4 次误摘 intent。
func TestReadyResetsIdentifyFailureStreak(t *testing.T) {
	bot, err := New(Config{AppID: "A", Secret: "S"})
	if err != nil {
		t.Fatal(err)
	}
	bot.noteIdentifyFailure()
	bot.noteIdentifyFailure()
	bot.ready(json.RawMessage(`{"session_id":"s","user":{"username":"test"}}`))
	if got := bot.identifyFailures.Load(); got != 0 {
		t.Fatalf("READY 后计数=%d, want 0", got)
	}
	bot.noteIdentifyFailure()
	bot.noteIdentifyFailure()
	if !bot.memberEvents.Load() {
		t.Fatal("READY 后只失败 2 次, 不应摘 1<<24")
	}
	bot.noteIdentifyFailure()
	if bot.memberEvents.Load() {
		t.Fatal("READY 后连续第 3 次失败应摘 1<<24")
	}
}

// identify 阶段退避封顶 5s: intent/权限误配时不会无限退避。
func TestIdentifyFailureBackoffIsCapped(t *testing.T) {
	bot, err := New(Config{AppID: "A", Secret: "S"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		wait := bot.nextDelay(&gatewayIdentifyError{Err: errors.New("4009")})
		if wait <= 0 || wait > identifyRetryMax {
			t.Fatalf("第 %d 次 identify 退避=%v, 必须在 (0, %v]", i+1, wait, identifyRetryMax)
		}
	}
	bot.backoff.reset()
	if wait := bot.nextDelay(&gatewayIdentifyError{}); wait != time.Second {
		t.Fatalf("重置后首次退避=%v, want 1s", wait)
	}
	// 机器人被下架/封禁仍保持长退避, 不被 identify 上限影响。
	if wait := bot.nextDelay(errBotUnavailable); wait != 5*time.Minute {
		t.Fatalf("bot 不可用退避=%v, want 5m", wait)
	}
}

// endSession 必须在 run 返回后读取 identifySent/readySeen。这条测试覆盖
// 读取顺序: 标志在会话里置位后, 结束时必须被看到并计数。
func TestEndSessionReadsFlagsSetDuringRun(t *testing.T) {
	bot, err := New(Config{AppID: "A", Secret: "S"})
	if err != nil {
		t.Fatal(err)
	}
	sess := &gatewaySession{cli: bot}
	sess.identifySent.Store(true) // run() 里发送 identify 后置位
	identifySent, readySeen := bot.endSession(context.Background(), sess)
	if !identifySent || readySeen {
		t.Fatalf("endSession 读取结果错误: identifySent=%v readySeen=%v", identifySent, readySeen)
	}
	if got := bot.identifyFailures.Load(); got != 1 {
		t.Fatalf("identify 未就绪没有计数: %d", got)
	}
}

// finishSession 只统计真正发过 identify 的会话; 连不上网关、以及已经
// 收到 READY 的正常断线都不许计入连续失败。
func TestFinishSessionCountsOnlyUnreadyIdentify(t *testing.T) {
	bot, err := New(Config{AppID: "A", Secret: "S"})
	if err != nil {
		t.Fatal(err)
	}
	bot.finishSession(false, false, false) // 拨号/Hello 失败
	if got := bot.identifyFailures.Load(); got != 0 {
		t.Fatalf("未发 identify 也计数了: %d", got)
	}
	bot.finishSession(true, false, false) // identify 后无 READY
	if got := bot.identifyFailures.Load(); got != 1 {
		t.Fatalf("identify 未就绪计数=%d, want 1", got)
	}
	bot.finishSession(true, false, true) // closeReason 已计过
	if got := bot.identifyFailures.Load(); got != 1 {
		t.Fatalf("同一会话被双计: %d", got)
	}
	bot.finishSession(true, true, false) // READY 后正常断线
	if got := bot.identifyFailures.Load(); got != 0 {
		t.Fatalf("READY 后未清零: %d", got)
	}
}