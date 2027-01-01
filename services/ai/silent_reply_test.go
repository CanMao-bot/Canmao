package ai

import (
	"context"
	"testing"
)

// 发送边界兜底：[SILENT]/[silent]/SILENT 都不能作为正文发出。
func TestDeliverFinalReplySuppressesSilentMarkers(t *testing.T) {
	s := securityFixture(t)
	for _, marker := range []string{"[SILENT]", " [silent] ", "SILENT", "【SILENT】", "`[SILENT]`"} {
		ev := securityEvent("1", "", "hi")
		if sent := s.deliverFinalReply(context.Background(), ev, marker); sent != "" {
			t.Fatalf("静默标记 %q 被当作消息发送: %q", marker, sent)
		}
	}
	if got := drainSent(s); len(got) != 0 {
		t.Fatalf("静默标记被发送: %v", got)
	}
}
