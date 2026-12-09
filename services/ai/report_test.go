package ai

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gobot/adapter"
	"gobot/core"
	workspacestore "gobot/store/workspace"
)

type progressRecorder struct {
	mu        sync.Mutex
	seq       int
	texts     []string
	uploads   []string
	uploadErr error
}

func (r *progressRecorder) SendMessageWithReceipt(_ context.Context, _, _ string, segs []core.Segment) (string, error) {
	r.mu.Lock()
	r.seq++
	id := fmt.Sprint(r.seq)
	r.texts = append(r.texts, segmentsText(segs))
	r.mu.Unlock()
	return id, nil
}

func (r *progressRecorder) SendGroupMsg(_, _ string, segs []core.Segment) error {
	r.mu.Lock()
	r.seq++
	r.texts = append(r.texts, segmentsText(segs))
	r.mu.Unlock()
	return nil
}

func (r *progressRecorder) SendPrivateMsg(_ string, segs []core.Segment) error {
	r.mu.Lock()
	r.seq++
	r.texts = append(r.texts, segmentsText(segs))
	r.mu.Unlock()
	return nil
}

func (r *progressRecorder) UploadGroupFile(_, path, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uploads = append(r.uploads, name+"|"+path)
	return r.uploadErr
}

func (r *progressRecorder) UploadPrivateFile(_, path, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uploads = append(r.uploads, name+"|"+path)
	return r.uploadErr
}

func (r *progressRecorder) snapshot() ([]string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.texts...), append([]string(nil), r.uploads...)
}

func reportFixture(t *testing.T) (*Service, *progressRecorder, *workspacestore.Store) {
	t.Helper()
	svc := securityFixture(t)
	recorder := &progressRecorder{}
	svc.bot.SetSender(recorder)
	ws, err := workspacestore.New(filepath.Join(t.TempDir(), "workspaces"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	svc.workspaces = ws
	return svc, recorder, ws
}

func reportContent() string {
	return "# 测试报告\n结论：全部通过。\n范围：B9 验收。\n风险：无。\n\n" + strings.Repeat("正文段落必须完整保留。", 80)
}

func TestLongFinalReplyBecomesFileAttachment(t *testing.T) {
	svc, recorder, ws := reportFixture(t)
	ev := securityEvent("3", "", "生成报告")
	ctx := core.WithEvent(context.Background(), ev)
	reply := reportContent()
	if !needsReportFile(&svc.cfg.AI, reply) {
		t.Fatal("测试正文没有触发文件阈值")
	}

	sent := svc.deliverFinalReply(ctx, ev, reply)
	texts, uploads := recorder.snapshot()
	if len(uploads) != 1 {
		t.Fatalf("应走现有文件上传链路 1 次, got %d", len(uploads))
	}
	if len(texts) != 1 {
		t.Fatalf("聊天里应只有一条短摘要, got %d: %+v", len(texts), texts)
	}
	dir, err := ws.Directory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "reports", "*.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("工作区应生成 1 个 .md 报告: %v %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != reply {
		t.Fatalf("报告内容不完整: got %d bytes, want %d", len(data), len(reply))
	}
	name := filepath.Base(files[0])
	if !strings.Contains(uploads[0], name) {
		t.Fatalf("上传附件名不是报告文件: %q", uploads[0])
	}
	if !strings.Contains(sent, "完整报告见附件: "+name) {
		t.Fatalf("聊天摘要缺少附件名: %q", sent)
	}
	if strings.Contains(sent, "正文段落必须完整保留。") {
		t.Fatalf("完整正文不应塞回聊天: %q", sent)
	}
	if lines := strings.Count(sent, "\n") + 1; lines > 4 {
		t.Fatalf("聊天正文超过 3 行结论 + 附件名: %d 行\n%s", lines, sent)
	}
}

func TestReportAttachmentFailureKeepsContentAndPath(t *testing.T) {
	svc, recorder, ws := reportFixture(t)
	recorder.uploadErr = &adapter.APIError{Action: "upload_media", Status: 400, Code: 40093002, Message: "超过当日文件容量"}
	ev := securityEvent("3", "", "生成报告")
	ctx := core.WithEvent(context.Background(), ev)
	reply := reportContent()

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	sent := svc.deliverFinalReply(ctx, ev, reply)
	texts, _ := recorder.snapshot()
	if len(texts) != 1 {
		t.Fatalf("附件失败后仍应发一条降级正文, got %d", len(texts))
	}
	dir, err := ws.Directory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "reports", "*.md"))
	if len(files) != 1 {
		t.Fatalf("附件失败不能删掉本地报告: %v", files)
	}
	data, _ := os.ReadFile(files[0])
	if string(data) != reply {
		t.Fatal("附件失败后本地报告内容不完整")
	}
	if !strings.Contains(sent, "附件发送失败") || !strings.Contains(sent, files[0]) {
		t.Fatalf("降级正文必须包含失败说明与文件路径: %q", sent)
	}
	if !strings.Contains(buf.String(), "WARN report_attachment_failed") || !strings.Contains(buf.String(), "40093002") {
		t.Fatalf("附件失败必须留下 WARN 与错误码: %s", buf.String())
	}
}

func TestShortFinalReplyStaysInChat(t *testing.T) {
	svc, recorder, ws := reportFixture(t)
	ev := securityEvent("3", "", "简单问题")
	ctx := core.WithEvent(context.Background(), ev)
	reply := "结论：今天没有异常。"

	sent := svc.deliverFinalReply(ctx, ev, reply)
	texts, uploads := recorder.snapshot()
	if sent != reply || len(texts) != 1 || texts[0] != reply {
		t.Fatalf("短回复应直接发聊天: sent=%q texts=%+v", sent, texts)
	}
	if len(uploads) != 0 {
		t.Fatalf("短回复不应上传附件: %+v", uploads)
	}
	dir, _ := ws.Directory(ctx)
	if files, _ := filepath.Glob(filepath.Join(dir, "reports", "*")); len(files) != 0 {
		t.Fatalf("短回复不应生成报告文件: %v", files)
	}
}

func TestReportExtensionHonorsTxtConfig(t *testing.T) {
	svc, _, ws := reportFixture(t)
	svc.cfg.AI.ReportFileExt = "txt"
	ev := securityEvent("3", "", "生成报告")
	ctx := core.WithEvent(context.Background(), ev)
	svc.deliverFinalReply(ctx, ev, reportContent())
	dir, _ := ws.Directory(ctx)
	files, _ := filepath.Glob(filepath.Join(dir, "reports", "*.txt"))
	if len(files) != 1 {
		t.Fatalf("report_file_ext=txt 时应生成 .txt: %v", files)
	}
}

// 最终回复与已发送的进度完全相同时不能再发一遍；qqOutputState 的去重
// 是“失败播报 + 最终回复”不刷屏的最后一道闸。
func TestFinalReplyDoesNotRepeatSentProgress(t *testing.T) {
	svc, recorder, _ := reportFixture(t)
	ev := securityEvent("3", "", "执行")
	ctx := core.WithEvent(context.Background(), ev)
	ctx = context.WithValue(ctx, qqOutputKey{}, &qqOutputState{sent: map[qqMessageTarget]map[string]bool{}})
	target, _ := qqMessageTargetFor(ev, nil)
	if _, err := svc.sendQQMessage(ctx, target, "同一条结论"); err != nil {
		t.Fatal(err)
	}
	if sent := svc.deliverFinalReply(ctx, ev, "同一条结论"); sent != "" {
		t.Fatalf("重复结论应被抑制, got %q", sent)
	}
	texts, _ := recorder.snapshot()
	if len(texts) != 1 {
		t.Fatalf("相同正文只应出现一次, got %d: %+v", len(texts), texts)
	}
}
