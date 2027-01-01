package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gobot/core"
)

// 一次 turn 里的三条中间播报 + 一条最终回复必须复用同一个 msg_id,
// msg_seq 严格为 1,2,3,4。真机实测: 同一 msg_id 上递增 seq 全部 200,
// 回退会被 40054005 去重拒绝。这里用假 HTTP 平台断言实际发出的报文。
func TestTurnProgressAndFinalShareIncrementingSeq(t *testing.T) {
	bot, platform := newTestBot(t)
	bot.anchors.observe("g:G10", "U1", "MSG_A")

	for _, text := range []string{
		"【进度】正在执行 run_command：go test ./...（预计 1~3 分钟）",
		"【进度】已进行 12 秒，正在执行 browser：open https://example.com",
		"【进度】本轮已完成 5 次工具调用（预算 3200），继续执行中",
	} {
		if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment(text)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := bot.SendGroupMsg("G10", "U1", []core.Segment{core.TextSegment("最终结论")}); err != nil {
		t.Fatal(err)
	}

	requests := platform.sendRequests()
	if len(requests) != 4 {
		t.Fatalf("期望 3 条播报 + 1 条最终回复, got %d: %+v", len(requests), requests)
	}
	for i, request := range requests {
		if request["msg_id"] != "MSG_A" {
			t.Fatalf("第 %d 条消息没有复用同一 msg_id: %+v", i+1, request)
		}
		if got := intValue(request["msg_seq"]); got != i+1 {
			t.Fatalf("第 %d 条消息的 msg_seq=%d, 期望 %d: %+v", i+1, got, i+1, request)
		}
	}
}

// 最终报告必须作为附件消息(msg_type=7 + media.file_info)发出,
// 不能把报告正文塞进 content。这里直接走现有的 UploadGroupFile 链路。
func TestReportFileIsSentAsAttachmentNotContent(t *testing.T) {
	bot, platform := newTestBot(t)
	bot.anchors.observe("g:G10", "U1", "MSG_A")
	path := filepath.Join(t.TempDir(), "report.md")
	if err := os.WriteFile(path, []byte("# 报告\n完整内容"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := bot.UploadGroupFile("G10", path, "report.md"); err != nil {
		t.Fatal(err)
	}

	upload := platform.lastRequest(func(r recordedRequest) bool {
		return r.Method == "POST" && strings.HasSuffix(r.Path, "/files")
	})
	if upload.Body == nil || intValue(upload.Body["file_type"]) != 4 {
		t.Fatalf("报告没有走文件上传接口: %+v", upload)
	}
	requests := platform.sendRequests()
	if len(requests) != 1 {
		t.Fatalf("期望 1 条附件消息, got %d: %+v", len(requests), requests)
	}
	message := requests[0]
	if intValue(message["msg_type"]) != 7 {
		t.Fatalf("附件消息 msg_type 应为 7: %+v", message)
	}
	media, ok := message["media"].(map[string]interface{})
	if !ok || media["file_info"] != "FILE_INFO" {
		t.Fatalf("附件消息缺少 file_info: %+v", message)
	}
	if _, exists := message["content"]; exists {
		t.Fatalf("附件消息不能带正文 content: %+v", message)
	}
	if message["msg_id"] != "MSG_A" || intValue(message["msg_seq"]) != 1 {
		t.Fatalf("附件消息也应复用同一 msg_id 的递增 seq: %+v", message)
	}
}
