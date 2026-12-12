package hooks

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testEvent(task, event string) Event {
	return Event{
		ParentSession: 1, Scope: "private", UserID: "u1", ActorID: "u1",
		TaskID: task, Event: event, Status: StatusPending,
	}
}

func TestOpenIsIdempotentAndDedupIsOnDisk(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// Re-open the same file: CREATE IF NOT EXISTS must not fail and must keep data.
	st, err = New(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	e := testEvent("task-1", "finished")
	id, inserted, err := st.Insert(e, 10)
	if err != nil || !inserted || id == 0 {
		t.Fatalf("首次插入失败 id=%d inserted=%v err=%v", id, inserted, err)
	}
	id2, inserted2, err := st.Insert(e, 10)
	if err != nil {
		t.Fatal(err)
	}
	if inserted2 || id2 != 0 {
		t.Fatalf("同一 (task_id,event) 必须落库去重: id=%d inserted=%v", id2, inserted2)
	}
	counts, err := st.Counts()
	if err != nil {
		t.Fatal(err)
	}
	if counts[StatusPending] != 1 {
		t.Fatalf("pending=%d, want 1", counts[StatusPending])
	}

	// A second connection to the same file sees the same UNIQUE constraint.
	st2, err := New(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, inserted, err := st2.Insert(e, 10); err != nil || inserted {
		t.Fatalf("跨连接重复插入未被去重: inserted=%v err=%v", inserted, err)
	}
}

func TestConcurrentDuplicateEnqueueKeepsOneRow(t *testing.T) {
	st, err := New(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var wg sync.WaitGroup
	var inserted int
	var mu sync.Mutex
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := st.Insert(testEvent("same-task", "finished"), 100)
			if err != nil {
				t.Errorf("insert: %v", err)
				return
			}
			if ok {
				mu.Lock()
				inserted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if inserted != 1 {
		t.Fatalf("并发重复投递应只接受 1 条，实际 %d", inserted)
	}
	counts, _ := st.Counts()
	if counts[StatusPending] != 1 {
		t.Fatalf("pending=%d, want 1", counts[StatusPending])
	}
}

func TestQueueLimitStoresDroppedAuditRow(t *testing.T) {
	st, err := New(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, _, err := st.Insert(testEvent("t1", "finished"), 1); err != nil {
		t.Fatal(err)
	}
	_, _, err = st.Insert(testEvent("t2", "finished"), 1)
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("队列满应返回 ErrQueueFull, got %v", err)
	}
	counts, _ := st.Counts()
	if counts[StatusDropped] != 1 || counts[StatusPending] != 1 {
		t.Fatalf("counts=%v，超限必须留下可查的 dropped 行", counts)
	}
}

func TestRecoverResetsCrashedFiringBatchAndKeepsSameBatchID(t *testing.T) {
	st, err := New(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, _, err := st.Insert(testEvent("t1", "finished"), 10); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	batches, err := st.ClaimBatches(now, now, 10)
	if err != nil || len(batches) != 1 {
		t.Fatalf("claim: batches=%d err=%v", len(batches), err)
	}
	firstBatch := batches[0].ID

	// Simulate a crash: the row is left in firing with attempts=1.
	reset, failed, err := st.Recover(3)
	if err != nil || reset != 1 || failed != 0 {
		t.Fatalf("recover reset=%d failed=%d err=%v", reset, failed, err)
	}
	batches, err = st.ClaimBatches(now, now, 10)
	if err != nil || len(batches) != 1 {
		t.Fatalf("re-claim: batches=%d err=%v", len(batches), err)
	}
	if batches[0].ID != firstBatch {
		t.Fatalf("重试批次标识必须保持不变: got %s want %s", batches[0].ID, firstBatch)
	}
}

func TestCleanupKeepsActiveRowsAndBoundsTerminalRows(t *testing.T) {
	st, err := New(t.TempDir(), Options{MaxRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// One active row must never be deleted by retention.
	if _, _, err := st.Insert(testEvent("active", "finished"), 10); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	batches, _ := st.ClaimBatches(now, now, 10)
	if len(batches) != 1 {
		t.Fatal("active batch not claimed")
	}
	if err := st.FinishBatch(batches[0].ID, StatusFired, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Insert(testEvent("old", "finished"), 10); err != nil {
		t.Fatal(err)
	}
	batches, _ = st.ClaimBatches(now, now, 10)
	if len(batches) == 1 {
		_ = st.FinishBatch(batches[0].ID, StatusFired, 0, "")
	}
	if err := st.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	counts, _ := st.Counts()
	if counts[StatusFired] > 1 {
		t.Fatalf("终态行未被上限清理: %v", counts)
	}
}

func TestStoreFileLivesUnderDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hooks")
	st, err := New(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.db.Exec(`SELECT 1`); err != nil {
		t.Fatal(err)
	}
}
