package ai

import (
	"bytes"
	"context"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gobot/adapter"
	"gobot/core"
	"gobot/services/autonote"
	"gobot/services/subagent"
)

// 硬线 4：主动消息推送失败（40034105/40054005）或群不允许主动消息时，
// 结论必须写进对应 scope 的记忆层，而不是消失。
type failingSender struct {
	code   int
	allow  bool
	sends  atomic.Int32
	reject bool
}

func (f *failingSender) SendGroupMsg(_, _ string, _ []core.Segment) error {
	f.sends.Add(1)
	if f.reject {
		return &adapter.APIError{Action: "send_group_message", Code: f.code, Message: "fake platform error"}
	}
	return nil
}

func (f *failingSender) SendPrivateMsg(_ string, _ []core.Segment) error {
	f.sends.Add(1)
	if f.reject {
		return &adapter.APIError{Action: "send_private_message", Code: f.code, Message: "fake platform error"}
	}
	return nil
}

func (f *failingSender) ProactiveAllowed(context.Context, string) (bool, error) { return f.allow, nil }

type okRunner struct{}

func (okRunner) Run(context.Context, subagent.RunRequest) (subagent.RunResult, error) {
	return subagent.RunResult{Summary: "结论 OK", Output: "完整输出 OK"}, nil
}

func noteContains(t *testing.T, root, marker string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr == nil && strings.Contains(string(data), marker) {
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestPushFailureFallsBackToScopedMemory(t *testing.T) {
	cases := []struct {
		name   string
		sender *failingSender
	}{
		{"code-40034105", &failingSender{code: 40034105, allow: true, reject: true}},
		{"code-40054005", &failingSender{code: 40054005, allow: true, reject: true}},
		{"allow-proactive-false", &failingSender{code: 0, allow: false, reject: false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := securityFixture(t)
			s.bot.SetSender(tc.sender)
			root := t.TempDir()
			noteSvc := autonote.New(autonote.Config{Root: root})
			s.SetNotes(noteSvc)

			mgr := subagent.New(subagent.Config{})
			mgr.SetRunner(okRunner{})
			mgr.SetDeliverer(subagentDelivery{svc: s})
			ctx, cancel := context.WithCancel(context.Background())
			mgr.Start(ctx)
			defer func() {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer stopCancel()
				_ = mgr.Stop(stopCtx)
				cancel()
			}()

			marker := "FALLBACK-MARKER-" + tc.name
			spec := subagent.Spec{
				Task:    "后台任务 " + marker,
				Scope:   subagent.Scope{Kind: "group", GroupID: "7"},
				ActorID: "1",
				Notify:  true,
			}
			task, err := mgr.Spawn(spec, 0)
			if err != nil {
				t.Fatal(err)
			}
			done, ok := mgr.Wait(context.Background(), task.ID, 30*time.Second)
			if !ok {
				t.Fatal("任务未结束")
			}
			if done.Delivery.Pushed {
				t.Fatal("推送应当失败")
			}
			if done.Delivery.FallbackPath == "" {
				t.Fatalf("推送失败必须降级写记忆层，delivery=%+v", done.Delivery)
			}
			if !noteContains(t, root, marker) {
				t.Fatalf("记忆层里找不到结论 %s", marker)
			}
			if tc.name == "allow-proactive-false" && tc.sender.sends.Load() != 0 {
				t.Fatalf("allow_proactive_msg=false 时不应尝试发送，实际发送 %d 次", tc.sender.sends.Load())
			}
		})
	}
}

// 推送成功时不应写降级笔记（避免重复）。
func TestPushSuccessDoesNotWriteFallback(t *testing.T) {
	s := securityFixture(t)
	sender := &failingSender{code: 0, allow: true, reject: false}
	s.bot.SetSender(sender)
	root := t.TempDir()
	s.SetNotes(autonote.New(autonote.Config{Root: root}))

	mgr := subagent.New(subagent.Config{})
	mgr.SetRunner(okRunner{})
	mgr.SetDeliverer(subagentDelivery{svc: s})
	ctx, cancel := context.WithCancel(context.Background())
	mgr.Start(ctx)
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		_ = mgr.Stop(stopCtx)
		cancel()
	}()
	task, err := mgr.Spawn(subagent.Spec{
		Task: "成功的后台任务", Scope: subagent.Scope{Kind: "group", GroupID: "7"}, ActorID: "1", Notify: true,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	done, ok := mgr.Wait(context.Background(), task.ID, 30*time.Second)
	if !ok || !done.Delivery.Pushed {
		t.Fatalf("应推送成功: %+v", done)
	}
	if done.Delivery.FallbackPath != "" {
		t.Fatalf("推送成功不应写降级笔记: %s", done.Delivery.FallbackPath)
	}
	if sender.sends.Load() == 0 {
		t.Fatal("没有实际发送")
	}
}

// ---- ① 长结论走 reports/*.md 附件, 与主回复同一套判定 ----

func longSubagentTask() subagent.Task {
	return subagent.Task{
		ID:      "task-long",
		Status:  subagent.StatusSucceeded,
		Task:    "跑全量测试",
		Summary: "33 个包全绿",
		Output:  strings.Repeat("完整输出第 N 段，必须原样进报告文件。\n", 120),
		Files:   []string{"reports/b13.md"},
		Scope:   subagent.Scope{Kind: "private", UserID: "3"},
		ActorID: "3",
	}
}

func TestLongSubagentReportGoesThroughAttachment(t *testing.T) {
	svc, recorder, ws := reportFixture(t)
	task := longSubagentTask()
	if !needsReportFile(&svc.cfg.AI, formatSubagentDelivery(task, 0)) {
		t.Fatal("测试正文没有触发报告阈值, 断言会空跑")
	}

	got := (subagentDelivery{svc: svc}).Deliver(context.Background(), task)
	if !got.Pushed || got.Error != "" {
		t.Fatalf("长结论应推送成功: %+v", got)
	}
	texts, uploads := recorder.snapshot()
	if len(uploads) != 1 {
		t.Fatalf("长结论应上传 1 个附件, got %d: %+v", len(uploads), uploads)
	}
	if len(texts) != 1 {
		t.Fatalf("聊天里应只有一条短摘要, got %d: %+v", len(texts), texts)
	}
	text := texts[0]
	if !strings.Contains(text, "完整报告见附件") {
		t.Fatalf("摘要缺少附件说明: %q", text)
	}
	if !strings.Contains(text, "结论: 33 个包全绿") {
		t.Fatalf("摘要丢了结论: %q", text)
	}
	if !strings.Contains(text, "产出文件: reports/b13.md") {
		t.Fatalf("摘要丢了产出文件路径: %q", text)
	}
	if strings.Contains(text, "完整输出第 N 段") {
		t.Fatalf("完整正文不应塞回聊天: %q", text)
	}
	if n := len([]rune(text)); n > 500 {
		t.Fatalf("摘要长度 %d 已超过报告阈值, 等于把正文截断当摘要", n)
	}

	ctx := core.WithEvent(context.Background(), securityEvent("3", "", ""))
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
	if !strings.Contains(string(data), "完整输出第 N 段") || !strings.Contains(string(data), "结论: 33 个包全绿") {
		t.Fatalf("报告文件内容不完整: %d bytes", len(data))
	}
	if name := filepath.Base(files[0]); !strings.Contains(uploads[0], name) {
		t.Fatalf("上传的附件不是这份报告: upload=%q file=%q", uploads[0], name)
	}
}

func TestShortSubagentDeliveryStaysPlainText(t *testing.T) {
	svc, recorder, ws := reportFixture(t)
	task := subagent.Task{
		ID:      "task-short",
		Status:  subagent.StatusSucceeded,
		Task:    "查磁盘",
		Summary: "磁盘够用",
		Output:  "剩余 42GB",
		Scope:   subagent.Scope{Kind: "private", UserID: "3"},
		ActorID: "3",
	}

	got := (subagentDelivery{svc: svc}).Deliver(context.Background(), task)
	if !got.Pushed {
		t.Fatalf("短结论应推送成功: %+v", got)
	}
	texts, uploads := recorder.snapshot()
	if len(texts) != 1 || len(uploads) != 0 {
		t.Fatalf("短结论应直接发文本且不发附件: texts=%+v uploads=%+v", texts, uploads)
	}
	if !strings.Contains(texts[0], "结论: 磁盘够用") || !strings.Contains(texts[0], "剩余 42GB") {
		t.Fatalf("短结论内容不完整: %q", texts[0])
	}
	ctx := core.WithEvent(context.Background(), securityEvent("3", "", ""))
	dir, _ := ws.Directory(ctx)
	if files, _ := filepath.Glob(filepath.Join(dir, "reports", "*")); len(files) != 0 {
		t.Fatalf("短结论不应生成报告文件: %v", files)
	}
}

func TestSubagentAttachmentFailureKeepsContentAndPath(t *testing.T) {
	svc, recorder, ws := reportFixture(t)
	recorder.uploadErr = &adapter.APIError{Action: "upload_media", Status: 400, Code: 40093002, Message: "超过当日文件容量"}

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	got := (subagentDelivery{svc: svc}).Deliver(context.Background(), longSubagentTask())
	if !got.Pushed {
		t.Fatalf("附件失败但降级正文已送达, 不应算整体推送失败: %+v", got)
	}
	texts, _ := recorder.snapshot()
	if len(texts) != 1 {
		t.Fatalf("附件失败后仍应发一条降级正文, got %d", len(texts))
	}
	ctx := core.WithEvent(context.Background(), securityEvent("3", "", ""))
	dir, err := ws.Directory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "reports", "*.md"))
	if len(files) != 1 {
		t.Fatalf("附件失败不能删掉本地报告: %v", files)
	}
	data, _ := os.ReadFile(files[0])
	if !strings.Contains(string(data), "完整输出第 N 段") {
		t.Fatal("附件失败后本地报告内容不完整")
	}
	if !strings.Contains(texts[0], "附件发送失败") || !strings.Contains(texts[0], files[0]) {
		t.Fatalf("降级正文必须包含失败说明与文件路径: %q", texts[0])
	}
	if !strings.Contains(buf.String(), "WARN report_attachment_failed") || !strings.Contains(buf.String(), "40093002") {
		t.Fatalf("附件失败必须留下 WARN 与错误码: %s", buf.String())
	}
}
