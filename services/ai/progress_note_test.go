package ai

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestProgressNoteQuotaIsStricterInGroups(t *testing.T) {
	fixed := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	clock := &progressClock{t: fixed}

	groupTexts := 0
	group := newTrackerForTest(func(_ context.Context, _ string) error {
		groupTexts++
		return nil
	}, true, clock)
	group.throttle = 0
	if ok, _ := group.Note(context.Background(), "第一步"); !ok {
		t.Fatal("群聊第一条播报应发送")
	}
	group.waitIdle() // 发送与配额判定已解耦；等 worker 真正发完再断言。
	if ok, _ := group.Note(context.Background(), "第二步"); ok {
		t.Fatal("群聊每轮只允许 1 条普通播报")
	}
	if groupTexts != 1 {
		t.Fatalf("群聊播报次数 = %d, want 1", groupTexts)
	}

	privateTexts := 0
	private := newTrackerForTest(func(_ context.Context, _ string) error {
		privateTexts++
		return nil
	}, false, clock)
	private.throttle = 0
	for i := 0; i < 3; i++ {
		if ok, _ := private.Note(context.Background(), fmt.Sprintf("第%d步", i+1)); !ok {
			t.Fatalf("私聊第 %d 条应发送", i+1)
		}
	}
	if ok, _ := private.Note(context.Background(), "第4步"); ok {
		t.Fatal("私聊每轮上限 3 条")
	}
}

func TestProgressNoteRemovesEmptyTalkAndTruncates(t *testing.T) {
	got := sanitizeProgressNote("稍等，我马上就好。准备跑 go test ./...")
	for _, banned := range []string{"稍等", "马上"} {
		if strings.Contains(got, banned) {
			t.Fatalf("空转词 %q 没被删掉: %q", banned, got)
		}
	}
	if !strings.Contains(got, "go test") {
		t.Fatalf("事实部分被误删: %q", got)
	}
	long := sanitizeProgressNote(strings.Repeat("字", 80))
	if len([]rune(long)) != progressNoteMaxRunes {
		t.Fatalf("长 note 未截断到 %d 字: %d", progressNoteMaxRunes, len([]rune(long)))
	}
}
