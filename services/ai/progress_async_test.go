package ai

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// 发送被人为拖慢时，Note 只入队就返回，模型循环不被网络阻塞。
// 断言不比较墙钟耗时：发送函数进入后卡在 release 上，Note 仍必须返回。
func TestProgressNoteDoesNotBlockModelLoop(t *testing.T) {
	sendStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	sent := 0
	tracker := newTrackerForTest(func(context.Context, string) error {
		select {
		case sendStarted <- struct{}{}:
		default:
		}
		<-release
		mu.Lock()
		sent++
		mu.Unlock()
		return nil
	}, false, &progressClock{t: time.Now()})
	tracker.throttle = 0
	tracker.max = 10
	tracker.groupMax = 10

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		for i := 0; i < 3; i++ {
			if ok, _ := tracker.Note(context.Background(), fmt.Sprintf("第%d步", i+1)); !ok {
				t.Errorf("第 %d 条播报应被接受", i+1)
				return
			}
		}
	}()

	select {
	case <-sendStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("发送 worker 没有开始")
	}
	// 此刻发送函数仍卡在 release 上；Note 必须已经返回。
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("播报入队仍在等待发送，模型循环会被阻塞")
	}

	close(release)
	tracker.waitIdle()
	mu.Lock()
	defer mu.Unlock()
	if sent != 3 {
		t.Fatalf("放行后应发完 3 条, got %d", sent)
	}
}

// 并发入队：发送顺序与历史顺序一致，不重复。
func TestProgressConcurrentEnqueueKeepsOrderAndNoDuplicates(t *testing.T) {
	var mu sync.Mutex
	var sent, history []string
	tracker := newTrackerForTest(func(_ context.Context, text string) error {
		time.Sleep(time.Millisecond)
		mu.Lock()
		sent = append(sent, text)
		mu.Unlock()
		return nil
	}, false, &progressClock{t: time.Now()})
	tracker.record = func(text string) error {
		mu.Lock()
		history = append(history, text)
		mu.Unlock()
		return nil
	}
	tracker.throttle = 0
	tracker.max = 64
	tracker.groupMax = 64

	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if !tracker.enqueue(context.Background(), fmt.Sprintf("【进度】并发任务 %02d", i), false) {
				t.Errorf("第 %d 条并发播报被误拦", i)
			}
		}(i)
	}
	wg.Wait()
	tracker.waitIdle()

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != n || len(history) != n {
		t.Fatalf("并发播报条数不对: sent=%d history=%d want=%d", len(sent), len(history), n)
	}
	seen := map[string]bool{}
	for i := range sent {
		if sent[i] != history[i] {
			t.Fatalf("历史顺序与发送顺序不一致: #%d sent=%q history=%q", i, sent[i], history[i])
		}
		if seen[history[i]] {
			t.Fatalf("历史重复写入: %q", history[i])
		}
		seen[history[i]] = true
	}
}

// 配额语义是“不发”，不是“攒着晚点发”。
func TestProgressQuotaDropsInsteadOfQueueing(t *testing.T) {
	var mu sync.Mutex
	sent := 0
	tracker := newTrackerForTest(func(context.Context, string) error {
		mu.Lock()
		sent++
		mu.Unlock()
		return nil
	}, true, &progressClock{t: time.Now()})
	tracker.throttle = 0
	tracker.max = 3
	tracker.groupMax = 1

	if ok, _ := tracker.Note(context.Background(), "群里的第一条"); !ok {
		t.Fatal("第一条应发送")
	}
	tracker.waitIdle()
	for i := 0; i < 3; i++ {
		if ok, note := tracker.Note(context.Background(), fmt.Sprintf("群里第%d条", i+2)); ok {
			t.Fatalf("群配额用完仍接受播报: %s", note)
		}
	}
	tracker.waitIdle()

	mu.Lock()
	got := sent
	mu.Unlock()
	if got != 1 {
		t.Fatalf("群配额下应只发 1 条, got %d", got)
	}
	tracker.mu.Lock()
	queued, pending := len(tracker.queue), tracker.pending
	tracker.mu.Unlock()
	if queued != 0 || pending != 0 {
		t.Fatalf("被配额拦下的播报不应留在队列里: queue=%d pending=%d", queued, pending)
	}
}

// Stop 必须把已接受的消息发完再返回；Stop 之后不再接受新的播报。
func TestProgressStopDrainsAcceptedSends(t *testing.T) {
	var mu sync.Mutex
	var sent, history []string
	tracker := newTrackerForTest(func(_ context.Context, text string) error {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		sent = append(sent, text)
		mu.Unlock()
		return nil
	}, false, &progressClock{t: time.Now()})
	tracker.record = func(text string) error {
		mu.Lock()
		history = append(history, text)
		mu.Unlock()
		return nil
	}
	tracker.throttle = 0
	tracker.max = 10
	tracker.groupMax = 10

	for i := 0; i < 3; i++ {
		if !tracker.enqueue(context.Background(), fmt.Sprintf("【进度】停止前 %d", i), false) {
			t.Fatalf("第 %d 条应被接受", i)
		}
	}
	tracker.Stop()

	mu.Lock()
	if len(sent) != 3 || len(history) != 3 {
		mu.Unlock()
		t.Fatalf("Stop 未发完已接受的消息: sent=%d history=%d", len(sent), len(history))
	}
	for i := range sent {
		if sent[i] != history[i] {
			mu.Unlock()
			t.Fatalf("Stop 后历史顺序不一致: #%d", i)
		}
	}
	mu.Unlock()

	if tracker.enqueue(context.Background(), "【进度】停止之后", false) {
		t.Fatal("Stop 之后不应再接受播报")
	}
}
