package adapter

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"gobot/core"
)

// TestAnchorSequenceIsPerMessageIDUnderConcurrency: msg_seq 按 msg_id 维度从 1 严格递增,
// 并且并发取号不能重复、不能跳号。同一 msg_id 并发 2048 次取号必须恰好得到 1..2048。
func TestAnchorSequenceIsPerMessageIDUnderConcurrency(t *testing.T) {
	anchors := newAnchorCache()
	anchors.observe("g:G", "U1", "MSG_A")
	const workers, perWorker = 32, 64
	var wg sync.WaitGroup
	seqs := make(chan uint32, workers*perWorker)
	ids := make(chan string, workers*perWorker)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				id, seq := anchors.next(sendTarget{groupID: "G"}, nil)
				ids <- id
				seqs <- seq
			}
		}()
	}
	wg.Wait()
	close(ids)
	close(seqs)
	seen := make(map[uint32]bool, workers*perWorker)
	highest := uint32(0)
	for seq := range seqs {
		if seq == 0 || seen[seq] {
			t.Fatalf("duplicate or invalid msg_seq: %d", seq)
		}
		seen[seq] = true
		if seq > highest {
			highest = seq
		}
	}
	if len(seen) != workers*perWorker || highest != uint32(workers*perWorker) {
		t.Fatalf("sequence not contiguous: unique=%d highest=%d", len(seen), highest)
	}
	for id := range ids {
		if id != "MSG_A" {
			t.Fatalf("anchored to unexpected message: %q", id)
		}
	}
	// 换一个 msg_id 时序号重新从 1 开始, 说明计数按 msg_id 维度而不是按会话。
	anchors.observe("g:G", "U1", "MSG_B")
	if id, seq := anchors.next(sendTarget{groupID: "G"}, nil); id != "MSG_B" || seq != 1 {
		t.Fatalf("new msg_id did not restart at 1: id=%q seq=%d", id, seq)
	}
}

// TestAnchorStateIsRecycled: seq 状态不能无限增长。过期锚点(超过被动回复窗口)
// 必须被清掉, 存活状态总量必须压在硬上限内。
func TestAnchorStateIsRecycled(t *testing.T) {
	anchors := newAnchorCache()
	expired := time.Now().Add(-2 * maxPassiveAge)
	for i := 0; i < 100; i++ {
		scope := "g:" + strconv.Itoa(i)
		anchors.byScope[scope] = &anchor{id: "old", at: expired}
		anchors.byUser[userAnchorKey(scope, "U1")] = &anchor{id: "old", at: expired}
	}
	anchors.observe("g:new", "U1", "fresh")
	if len(anchors.byScope) != 1 || len(anchors.byUser) != 1 {
		t.Fatalf("expired anchors were not recycled: scope=%d user=%d", len(anchors.byScope), len(anchors.byUser))
	}
	if id, seq := anchors.next(sendTarget{groupID: "new"}, nil); id != "fresh" || seq != 1 {
		t.Fatalf("fresh anchor lost during recycling: id=%q seq=%d", id, seq)
	}

	// 大量存活锚点超过硬上限时按时间淘汰最旧的, 总量仍受控。
	flood := newAnchorCache()
	for i := 0; i < anchorHardLimit; i++ {
		flood.observe("g:"+strconv.Itoa(i), "U1", "m"+strconv.Itoa(i))
	}
	if total := len(flood.byScope) + len(flood.byUser); total > anchorHardLimit {
		t.Fatalf("anchor state exceeded hard limit: %d", total)
	}
	for scope, item := range flood.byScope {
		if time.Since(item.at) >= maxPassiveAge {
			t.Fatalf("expired anchor kept: %s", scope)
		}
	}
}

// TestAnchorEvictionDropsOldest: 超过硬上限时按时间从旧到新淘汰, 新锚点必须保留,
// 这样 flood 场景下最不可能再被回复的旧锚点先出局。
func TestAnchorEvictionDropsOldest(t *testing.T) {
	anchors := newAnchorCache()
	now := time.Now()
	for i := 0; i <= anchorHardLimit; i++ {
		anchors.byScope["g:"+strconv.Itoa(i)] = &anchor{
			id: "m" + strconv.Itoa(i),
			at: now.Add(-time.Duration(anchorHardLimit+1-i) * time.Second),
		}
	}
	anchors.observe("g:fresh", "U1", "fresh")
	if _, ok := anchors.byScope["g:0"]; ok {
		t.Fatal("oldest anchor survived eviction")
	}
	if _, ok := anchors.byScope["g:"+strconv.Itoa(anchorHardLimit)]; !ok {
		t.Fatal("newest pre-existing anchor was evicted")
	}
	if item, ok := anchors.byScope["g:fresh"]; !ok || item.id != "fresh" {
		t.Fatal("fresh anchor was evicted")
	}
	if total := len(anchors.byScope) + len(anchors.byUser); total > anchorHardLimit {
		t.Fatalf("anchor state exceeded hard limit: %d", total)
	}
}

// TestDeduplicatedMessageIsNotRetried: 40054005 是 msg_seq 记账错误的信号,
// 原样重试只会再次被拒; 必须只发一次并把错误交给调用方。
func TestDeduplicatedMessageIsNotRetried(t *testing.T) {
	bot, platform := newTestBot(t)
	platform.messageErrcode = codeMessageDeduplicated
	bot.SetEventHandler(func(ev *core.Event) {})
	bot.dispatch(atMessage("MSG_DUP", "你好", ""))
	_, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment("收到")})
	if APIErrorCode(err) != codeMessageDeduplicated {
		t.Fatalf("dedup error not surfaced: %v", err)
	}
	if requests := platform.sendRequests(); len(requests) != 1 {
		t.Fatalf("40054005 was retried: %d requests", len(requests))
	}
	if APIErrorRetryable(err) {
		t.Fatal("40054005 classified as retryable")
	}
	info, ok := QQErrorInfoByCode(codeMessageDeduplicated)
	if !ok || info.Retryable || info.Message != "消息被去重，请检查请求msgseq" {
		t.Fatalf("error table entry wrong: %+v ok=%v", info, ok)
	}
	// 未收录的业务错误保守地按不可重试处理。
	if APIErrorRetryable(&APIError{Code: 999999, Message: "unknown"}) {
		t.Fatal("unknown platform error classified as retryable")
	}
	if APIErrorRetryable(nil) {
		t.Fatal("nil error classified as retryable")
	}
}
